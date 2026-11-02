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
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"

	humiov1alpha1 "github.com/humio/humio-operator/api/v1alpha1"
	"github.com/humio/humio-operator/internal/controller/versions"
	"github.com/humio/humio-operator/internal/helpers"
	"github.com/humio/humio-operator/internal/kubernetes"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

const (
	targetReplicationFactor      = 2
	digestPartitionsCount        = 24
	HumioPortName                = "http"
	HumioPort                    = 8080
	ElasticPortName              = "es"
	ElasticPort                  = 9200
	PrometheusMetricsPortName    = "metrics"
	PrometheusMetricsPort        = 9090
	idpCertificateFilename       = "idp-certificate.pem"
	ExtraKafkaPropertiesFilename = "extra-kafka-properties.properties"
	ViewGroupPermissionsFilename = "view-group-permissions.json"
	RolePermissionsFilename      = "role-permissions.json"
	HumioContainerName           = "humio"
	InitContainerName            = "humio-init"
	isNodeUpPath                 = "/api/v1/is-node-up"

	// cluster-wide resources:
	initClusterRoleSuffix        = "init"
	initClusterRoleBindingSuffix = "init"

	// namespaced resources:
	HumioServiceAccountNameSuffix           = "humio"
	initServiceAccountNameSuffix            = "init"
	initServiceAccountSecretNameIdentifier  = "init"
	extraKafkaConfigsConfigMapNameSuffix    = "extra-kafka-configs"
	viewGroupPermissionsConfigMapNameSuffix = "view-group-permissions"
	rolePermissionsConfigMapNameSuffix      = "role-permissions"
	idpCertificateSecretNameSuffix          = "idp-certificate"

	// nodepool internal
	NodePoolFeatureAllowedAPIRequestType = "OperatorInternal"

	// NodeRoleIngestOnly is the NODE_ROLES value for ingest-only nodes.
	NodeRoleIngestOnly = "ingestonly"
	// NodeRoleLightweightIngestOnly is the NODE_ROLES value for lightweight-ingest-only nodes.
	NodeRoleLightweightIngestOnly = "lightweightingestonly"
	// NodeRoleHTTPOnly is the NODE_ROLES value for HTTP-only nodes (UI, query coord, ingest).
	NodeRoleHTTPOnly = "httponly"
	// EnvVarNodeRoles is the environment variable key for node role configuration.
	EnvVarNodeRoles = "NODE_ROLES"
)

type HumioNodePool struct {
	clusterName               string
	nodePoolName              string
	namespace                 string
	hostname                  string
	esHostname                string
	hostnameSource            humiov1alpha1.HumioHostnameSource
	esHostnameSource          humiov1alpha1.HumioESHostnameSource
	humioNodeConfig           humiov1alpha1.HumioNodeConfig
	tls                       *humiov1alpha1.HumioClusterTLSSpec
	idpCertificateSecretName  string
	viewGroupPermissions      string // Deprecated: Replaced by rolePermissions
	rolePermissions           string
	enableDownscalingFeature  bool
	targetReplicationFactor   int
	digestPartitionsCount     int
	path                      string
	ingress                   humiov1alpha1.HumioClusterIngressSpec
	clusterAnnotations        map[string]string
	state                     string
	zoneUnderMaintenance      string
	desiredPodRevision        int
	desiredPodHash            string
	desiredBootstrapTokenHash string
	podDisruptionBudget       *humiov1alpha1.HumioPodDisruptionBudgetSpec
	managedFieldsTracker      corev1.Pod
	statusDesiredReplicas     int32
	workloadServicesEnabled   bool
}

func nodePoolImage(poolImage, clusterImage string) string {
	if poolImage != "" {
		return poolImage
	}
	return clusterImage
}

func NewHumioNodeManagerFromHumioCluster(hc *humiov1alpha1.HumioCluster) *HumioNodePool {
	state := ""
	zoneUnderMaintenance := ""
	desiredPodRevision := 0
	desiredPodHash := ""
	desiredBootstrapTokenHash := ""
	var desiredReplicas int32
	for _, status := range hc.Status.NodePoolStatus {
		if status.Name == hc.Name {
			state = status.State
			zoneUnderMaintenance = status.ZoneUnderMaintenance
			desiredPodRevision = status.DesiredPodRevision
			desiredPodHash = status.DesiredPodHash
			desiredBootstrapTokenHash = status.DesiredBootstrapTokenHash
			desiredReplicas = status.DesiredReplicas
			break
		}
	}

	return &HumioNodePool{
		namespace:           hc.Namespace,
		clusterName:         hc.Name,
		hostname:            hc.Spec.Hostname,
		esHostname:          hc.Spec.ESHostname,
		hostnameSource:      hc.Spec.HostnameSource,
		esHostnameSource:    hc.Spec.ESHostnameSource,
		podDisruptionBudget: hc.Spec.PodDisruptionBudget,
		humioNodeConfig: humiov1alpha1.HumioNodeConfig{
			Image:       hc.Spec.Image,
			NodeCount:   hc.Spec.NodeCount,
			Autoscaling: hc.Spec.Autoscaling,
			DataVolumePersistentVolumeClaimSpecTemplate: hc.Spec.DataVolumePersistentVolumeClaimSpecTemplate,
			DataVolumePersistentVolumeClaimPolicy:       hc.Spec.DataVolumePersistentVolumeClaimPolicy,
			DataVolumeSource:                            hc.Spec.DataVolumeSource,
			DisableInitContainer:                        hc.Spec.DisableInitContainer,
			EnvironmentVariablesSource:                  hc.Spec.EnvironmentVariablesSource,
			PodAnnotations:                              hc.Spec.PodAnnotations,
			ShareProcessNamespace:                       hc.Spec.ShareProcessNamespace,
			HumioServiceAccountName:                     hc.Spec.HumioServiceAccountName,
			ImagePullSecrets:                            hc.Spec.ImagePullSecrets,
			HelperImage:                                 hc.Spec.HelperImage,
			ImagePullPolicy:                             hc.Spec.ImagePullPolicy,
			ContainerSecurityContext:                    hc.Spec.ContainerSecurityContext,
			ContainerStartupProbe:                       hc.Spec.ContainerStartupProbe,
			ContainerLivenessProbe:                      hc.Spec.ContainerLivenessProbe,
			ContainerReadinessProbe:                     hc.Spec.ContainerReadinessProbe,
			PodSecurityContext:                          hc.Spec.PodSecurityContext,
			Resources:                                   hc.Spec.Resources,
			Tolerations:                                 hc.Spec.Tolerations,
			TopologySpreadConstraints:                   hc.Spec.TopologySpreadConstraints,
			TerminationGracePeriodSeconds:               hc.Spec.TerminationGracePeriodSeconds,
			Affinity:                                    hc.Spec.Affinity,
			DNSPolicy:                                   hc.Spec.DNSPolicy,
			DNSConfig:                                   hc.Spec.DNSConfig,
			SidecarContainers:                           hc.Spec.SidecarContainers,
			ExtraInitContainers:                         hc.Spec.ExtraInitContainers,
			ExtraKafkaConfigs:                           hc.Spec.ExtraKafkaConfigs,
			ExtraHumioVolumeMounts:                      hc.Spec.ExtraHumioVolumeMounts,
			ExtraVolumes:                                hc.Spec.ExtraVolumes,
			HumioServiceAccountAnnotations:              hc.Spec.HumioServiceAccountAnnotations,
			HumioServiceLabels:                          hc.Spec.HumioServiceLabels,
			EnvironmentVariables:                        mergeEnvVars(hc.Spec.CommonEnvironmentVariables, hc.Spec.EnvironmentVariables),
			ImageSource:                                 hc.Spec.ImageSource,
			HumioESServicePort:                          hc.Spec.HumioESServicePort,
			HumioServicePort:                            hc.Spec.HumioServicePort,
			HumioServiceType:                            hc.Spec.HumioServiceType,
			HumioServiceAnnotations:                     hc.Spec.HumioServiceAnnotations,
			InitServiceAccountName:                      hc.Spec.InitServiceAccountName,
			PodLabels:                                   hc.Spec.PodLabels,
			UpdateStrategy:                              hc.Spec.UpdateStrategy,
			EvictionStrategy:                            hc.Spec.EvictionStrategy,
			DrainTimeoutSeconds:                         hc.Spec.DrainTimeoutSeconds,
			JoinStrategy:                                hc.Spec.JoinStrategy,
			JoinTimeoutSeconds:                          hc.Spec.JoinTimeoutSeconds,
			JoinBatchSize:                               hc.Spec.JoinBatchSize,
			PriorityClassName:                           hc.Spec.PriorityClassName,
			NodePoolFeatures:                            hc.Spec.NodePoolFeatures,
			DependencyCheck:                             hc.Spec.DependencyCheck,
			PodDisruptionBudget:                         hc.Spec.PodDisruptionBudget,
			ContainerLifecycle:                          hc.Spec.ContainerLifecycle,
			WorkloadTypes:                               hc.Spec.WorkloadTypes,
			EnableNodePoolService:                       hc.Spec.EnableNodePoolService,
			ExpireAfter:                                 hc.Spec.ExpireAfter,
		},
		tls:                       hc.Spec.TLS,
		idpCertificateSecretName:  hc.Spec.IdpCertificateSecretName,
		viewGroupPermissions:      hc.Spec.ViewGroupPermissions,
		rolePermissions:           hc.Spec.RolePermissions,
		enableDownscalingFeature:  hc.Spec.OperatorFeatureFlags.EnableDownscalingFeature,
		targetReplicationFactor:   hc.Spec.TargetReplicationFactor,
		digestPartitionsCount:     hc.Spec.DigestPartitionsCount,
		path:                      hc.Spec.Path,
		ingress:                   hc.Spec.Ingress,
		clusterAnnotations:        hc.Annotations,
		state:                     state,
		zoneUnderMaintenance:      zoneUnderMaintenance,
		desiredPodRevision:        desiredPodRevision,
		desiredPodHash:            desiredPodHash,
		desiredBootstrapTokenHash: desiredBootstrapTokenHash,
		statusDesiredReplicas:     desiredReplicas,
		workloadServicesEnabled:   len(hc.Spec.WorkloadServices) > 0,
	}
}

func NewHumioNodeManagerFromHumioNodePool(hc *humiov1alpha1.HumioCluster, hnp *humiov1alpha1.HumioNodePoolSpec) *HumioNodePool {
	state := ""
	zoneUnderMaintenance := ""
	desiredPodRevision := 0
	desiredPodHash := ""
	desiredBootstrapTokenHash := ""
	var desiredReplicas int32
	for _, status := range hc.Status.NodePoolStatus {
		if status.Name == strings.Join([]string{hc.Name, hnp.Name}, "-") {
			state = status.State
			zoneUnderMaintenance = status.ZoneUnderMaintenance
			desiredPodRevision = status.DesiredPodRevision
			desiredPodHash = status.DesiredPodHash
			desiredBootstrapTokenHash = status.DesiredBootstrapTokenHash
			desiredReplicas = status.DesiredReplicas
			break
		}
	}

	return &HumioNodePool{
		namespace:           hc.Namespace,
		clusterName:         hc.Name,
		nodePoolName:        hnp.Name,
		hostname:            hc.Spec.Hostname,
		esHostname:          hc.Spec.ESHostname,
		hostnameSource:      hc.Spec.HostnameSource,
		esHostnameSource:    hc.Spec.ESHostnameSource,
		podDisruptionBudget: hc.Spec.PodDisruptionBudget,
		humioNodeConfig: humiov1alpha1.HumioNodeConfig{
			Image:       nodePoolImage(hnp.Image, hc.Spec.Image),
			NodeCount:   hnp.HumioNodeConfig.NodeCount,
			Autoscaling: hnp.Autoscaling,
			DataVolumePersistentVolumeClaimSpecTemplate: hnp.DataVolumePersistentVolumeClaimSpecTemplate,
			DataVolumeSource:               hnp.DataVolumeSource,
			DisableInitContainer:           hnp.DisableInitContainer,
			EnvironmentVariablesSource:     hnp.EnvironmentVariablesSource,
			PodAnnotations:                 hnp.PodAnnotations,
			ShareProcessNamespace:          hnp.ShareProcessNamespace,
			HumioServiceAccountName:        hnp.HumioServiceAccountName,
			ImagePullSecrets:               hnp.ImagePullSecrets,
			HelperImage:                    hnp.HelperImage,
			ImagePullPolicy:                hnp.ImagePullPolicy,
			ContainerSecurityContext:       hnp.ContainerSecurityContext,
			ContainerStartupProbe:          hnp.ContainerStartupProbe,
			ContainerLivenessProbe:         hnp.ContainerLivenessProbe,
			ContainerReadinessProbe:        hnp.ContainerReadinessProbe,
			PodSecurityContext:             hnp.PodSecurityContext,
			Resources:                      hnp.Resources,
			Tolerations:                    hnp.Tolerations,
			TopologySpreadConstraints:      hnp.TopologySpreadConstraints,
			TerminationGracePeriodSeconds:  hnp.TerminationGracePeriodSeconds,
			Affinity:                       hnp.Affinity,
			DNSPolicy:                      hnp.DNSPolicy,
			DNSConfig:                      hnp.DNSConfig,
			SidecarContainers:              hnp.SidecarContainers,
			ExtraInitContainers:            hnp.ExtraInitContainers,
			ExtraKafkaConfigs:              hnp.ExtraKafkaConfigs,
			ExtraHumioVolumeMounts:         hnp.ExtraHumioVolumeMounts,
			ExtraVolumes:                   hnp.ExtraVolumes,
			HumioServiceAccountAnnotations: hnp.HumioServiceAccountAnnotations,
			HumioServiceLabels:             hnp.HumioServiceLabels,
			EnvironmentVariables:           mergeEnvVars(hc.Spec.CommonEnvironmentVariables, hnp.EnvironmentVariables),
			ImageSource:                    hnp.ImageSource,
			HumioESServicePort:             hnp.HumioESServicePort,
			HumioServicePort:               hnp.HumioServicePort,
			HumioServiceType:               hnp.HumioServiceType,
			HumioServiceAnnotations:        hnp.HumioServiceAnnotations,
			InitServiceAccountName:         hnp.InitServiceAccountName,
			PodLabels:                      hnp.PodLabels,
			UpdateStrategy:                 hnp.UpdateStrategy,
			// Read from the pool, not from hc.Spec. A pool inherits no top-level values, so a pool that
			// sets neither field gets the CRD default.
			EvictionStrategy:      hnp.EvictionStrategy,
			DrainTimeoutSeconds:   hnp.DrainTimeoutSeconds,
			JoinStrategy:          hnp.JoinStrategy,
			JoinTimeoutSeconds:    hnp.JoinTimeoutSeconds,
			JoinBatchSize:         hnp.JoinBatchSize,
			PriorityClassName:     hnp.PriorityClassName,
			NodePoolFeatures:      hnp.NodePoolFeatures,
			DependencyCheck:       hnp.DependencyCheck,
			PodDisruptionBudget:   hnp.PodDisruptionBudget,
			ContainerLifecycle:    hnp.ContainerLifecycle,
			WorkloadTypes:         hnp.WorkloadTypes,
			EnableNodePoolService: hnp.EnableNodePoolService,
			ExpireAfter:           expireAfterOrClusterDefault(hnp.ExpireAfter, hc.Spec.ExpireAfter),
		},
		tls:                       hc.Spec.TLS,
		idpCertificateSecretName:  hc.Spec.IdpCertificateSecretName,
		viewGroupPermissions:      hc.Spec.ViewGroupPermissions,
		rolePermissions:           hc.Spec.RolePermissions,
		enableDownscalingFeature:  hc.Spec.OperatorFeatureFlags.EnableDownscalingFeature,
		targetReplicationFactor:   hc.Spec.TargetReplicationFactor,
		digestPartitionsCount:     hc.Spec.DigestPartitionsCount,
		path:                      hc.Spec.Path,
		ingress:                   hc.Spec.Ingress,
		clusterAnnotations:        hc.Annotations,
		state:                     state,
		zoneUnderMaintenance:      zoneUnderMaintenance,
		desiredPodRevision:        desiredPodRevision,
		desiredPodHash:            desiredPodHash,
		desiredBootstrapTokenHash: desiredBootstrapTokenHash,
		statusDesiredReplicas:     desiredReplicas,
		workloadServicesEnabled:   len(hc.Spec.WorkloadServices) > 0,
	}
}

func (hnp *HumioNodePool) GetClusterName() string {
	return hnp.clusterName
}

func (hnp *HumioNodePool) GetNodePoolName() string {
	if hnp.nodePoolName == "" {
		return hnp.GetClusterName()
	}
	return strings.Join([]string{hnp.GetClusterName(), hnp.nodePoolName}, "-")
}

// GetRawNodePoolName returns the node pool suffix name without the cluster name prefix.
// Returns empty string for the default (cluster-level) node pool.
func (hnp *HumioNodePool) GetRawNodePoolName() string {
	return hnp.nodePoolName
}

func (hnp *HumioNodePool) GetNamespace() string {
	return hnp.namespace
}

func (hnp *HumioNodePool) GetHostname() string {
	return hnp.hostname
}

func (hnp *HumioNodePool) SetImage(image string) {
	hnp.humioNodeConfig.Image = image
}

func (hnp *HumioNodePool) GetImage() string {
	if hnp.humioNodeConfig.Image != "" {
		return hnp.humioNodeConfig.Image
	}

	if defaultImageFromEnvVar := helpers.GetDefaultHumioCoreImageFromEnvVar(); defaultImageFromEnvVar != "" {
		return defaultImageFromEnvVar
	}

	image := helpers.GetDefaultHumioCoreImageManagedFromEnvVar()
	if image == "" {
		image = versions.DefaultHumioImageVersion()
	}

	// we are setting a default, which means the operator manages the field
	// this is only for tracking purposes which sets the humio container image as a managed field on the humio pods.
	// as a result, the operator managed fields annotation will change while the pod hash annotation will not, however
	// due to the upgrade logic the pods will still be restarted if the operator-managed default humio image changes.
	// to avoid humio pod restarts during operator upgrades, it's required that image be set on the HumioCluster CR.
	hnp.AddManagedFieldForContainer(corev1.Container{
		Name:  HumioContainerName,
		Image: image,
	})

	return image
}

func (hnp *HumioNodePool) GetImageSource() *humiov1alpha1.HumioImageSource {
	return hnp.humioNodeConfig.ImageSource
}

func (hnp *HumioNodePool) GetHelperImage() string {
	if hnp.humioNodeConfig.HelperImage != "" {
		return hnp.humioNodeConfig.HelperImage
	}

	if defaultHelperImageFromEnvVar := helpers.GetDefaultHumioHelperImageFromEnvVar(); defaultHelperImageFromEnvVar != "" {
		return defaultHelperImageFromEnvVar
	}

	image := helpers.GetDefaultHumioHelperImageManagedFromEnvVar()
	if image == "" {
		image = versions.DefaultHelperImageVersion()
	}

	// we are setting a default, which means the operator manages the environment variable
	// in most cases, the helper image is not being set on the HumioCluster CR and instead the default is being set by
	// the operator. this becomes an operator managed field and since there is no additional upgrade logic around the
	// helper image upgrades, the humio pods are not restarted during an operator upgrade in this case.
	hnp.AddManagedFieldForContainer(corev1.Container{
		Name:  InitContainerName,
		Image: image,
	})

	return image
}

func (hnp *HumioNodePool) GetImagePullSecrets() []corev1.LocalObjectReference {
	return hnp.humioNodeConfig.ImagePullSecrets
}

func (hnp *HumioNodePool) GetImagePullPolicy() corev1.PullPolicy {
	return hnp.humioNodeConfig.ImagePullPolicy
}

func (hnp *HumioNodePool) GetEnvironmentVariablesSource() []corev1.EnvFromSource {
	return hnp.humioNodeConfig.EnvironmentVariablesSource
}

// IsDownscalingFeatureEnabled Checks if the LogScale version is >= v1.173.0 in order to use the reliable downscaling feature.
// If the LogScale version checks out, then it returns the value of the enableDownscalingFeature feature flag from the cluster configuration
func (hnp *HumioNodePool) IsDownscalingFeatureEnabled() bool {
	humioVersion := HumioVersionFromString(hnp.GetImage())
	if ok, _ := humioVersion.AtLeast(humioVersionMinimumForReliableDownscaling); !ok {
		return false
	}
	return hnp.enableDownscalingFeature
}

// GetEvictionStrategy returns the pool's eviction strategy.
//
// The fallback is Immediate, and the CRD default is Drain. Keep the difference. A pool built from a
// spec that skipped admission asked for nothing, and it must not inherit a Drain that can wait for
// ever.
func (hnp *HumioNodePool) GetEvictionStrategy() string {
	if hnp.humioNodeConfig.EvictionStrategy == "" {
		return humiov1alpha1.HumioNodeEvictionStrategyImmediate
	}
	return hnp.humioNodeConfig.EvictionStrategy
}

// GetDrainTimeoutSeconds returns the bound on a DrainTimeout wait.
//
// It falls back for the same reason as GetEvictionStrategy. A value of zero or less means unset.
func (hnp *HumioNodePool) GetDrainTimeoutSeconds() int32 {
	if hnp.humioNodeConfig.DrainTimeoutSeconds <= 0 {
		return humiov1alpha1.DefaultDrainTimeoutSeconds
	}
	return hnp.humioNodeConfig.DrainTimeoutSeconds
}

// GetJoinStrategy returns the pool's join strategy. An unset value is PodReady, the CRD default.
func (hnp *HumioNodePool) GetJoinStrategy() string {
	if hnp.humioNodeConfig.JoinStrategy == "" {
		return humiov1alpha1.HumioNodeJoinStrategyPodReady
	}
	return hnp.humioNodeConfig.JoinStrategy
}

// GetJoinTimeoutSeconds returns the wait of a Timeout join. The API server refuses Timeout with no
// time, so 0 comes only from a pool that skipped admission. It ends the wait at once.
func (hnp *HumioNodePool) GetJoinTimeoutSeconds() int32 {
	return max(hnp.humioNodeConfig.JoinTimeoutSeconds, 0)
}

// GetJoinBatchSize returns how many new nodes of the pool may join at one time. An unset value gives
// the CRD default.
func (hnp *HumioNodePool) GetJoinBatchSize() int32 {
	if hnp.humioNodeConfig.JoinBatchSize <= 0 {
		return humiov1alpha1.DefaultJoinBatchSize
	}
	return hnp.humioNodeConfig.JoinBatchSize
}

func (hnp *HumioNodePool) GetPodDisruptionBudget() *humiov1alpha1.HumioPodDisruptionBudgetSpec {
	if hnp.humioNodeConfig.PodDisruptionBudget != nil {
		return hnp.humioNodeConfig.PodDisruptionBudget
	}
	return hnp.podDisruptionBudget
}

func (hnp *HumioNodePool) GetPodDisruptionBudgetName() string {
	return fmt.Sprintf("%s-pdb", hnp.GetNodePoolName())
}

func (hnp *HumioNodePool) GetTargetReplicationFactor() int {
	if hnp.targetReplicationFactor != 0 {
		return hnp.targetReplicationFactor
	}
	return targetReplicationFactor
}

func (hnp *HumioNodePool) GetDigestPartitionsCount() int {
	if hnp.digestPartitionsCount != 0 {
		return hnp.digestPartitionsCount
	}
	return digestPartitionsCount
}

func (hnp *HumioNodePool) GetDesiredPodRevision() int {
	return hnp.desiredPodRevision
}

func (hnp *HumioNodePool) GetDesiredPodHash() string {
	return hnp.desiredPodHash
}

func (hnp *HumioNodePool) GetDesiredBootstrapTokenHash() string {
	return hnp.desiredBootstrapTokenHash
}

func (hnp *HumioNodePool) GetZoneUnderMaintenance() string {
	return hnp.zoneUnderMaintenance
}

func (hnp *HumioNodePool) GetState() string {
	return hnp.state
}

func (hnp *HumioNodePool) GetIngress() humiov1alpha1.HumioClusterIngressSpec {
	return hnp.ingress
}

func (hnp HumioNodePool) GetBootstrapTokenName() string {
	return hnp.clusterName
}

func (hnp *HumioNodePool) GetEnvironmentVariables() []corev1.EnvVar {
	envVars := make([]corev1.EnvVar, len(hnp.humioNodeConfig.EnvironmentVariables))
	copy(envVars, hnp.humioNodeConfig.EnvironmentVariables)

	scheme := "https"
	if !hnp.TLSEnabled() {
		scheme = "http" //nolint:goconst // URL scheme literal, unrelated to the HumioPortName port-name constant despite the coincidental value match
	}

	envDefaults := []corev1.EnvVar{
		{
			Name: "THIS_POD_IP",
			ValueFrom: &corev1.EnvVarSource{
				FieldRef: &corev1.ObjectFieldSelector{
					APIVersion: "v1",
					FieldPath:  "status.podIP",
				},
			},
		},
		{
			Name: "POD_NAME",
			ValueFrom: &corev1.EnvVarSource{
				FieldRef: &corev1.ObjectFieldSelector{
					APIVersion: "v1",
					FieldPath:  "metadata.name",
				},
			},
		},
		{
			Name: "POD_NAMESPACE",
			ValueFrom: &corev1.EnvVarSource{
				FieldRef: &corev1.ObjectFieldSelector{
					APIVersion: "v1",
					FieldPath:  "metadata.namespace",
				},
			},
		},

		{Name: "HUMIO_PORT", Value: strconv.Itoa(HumioPort)},
		{Name: "ELASTIC_PORT", Value: strconv.Itoa(ElasticPort)},
		{Name: "DEFAULT_DIGEST_REPLICATION_FACTOR", Value: strconv.Itoa(hnp.GetTargetReplicationFactor())},
		{Name: "DEFAULT_SEGMENT_REPLICATION_FACTOR", Value: strconv.Itoa(hnp.GetTargetReplicationFactor())},
		{Name: "INGEST_QUEUE_INITIAL_PARTITIONS", Value: strconv.Itoa(hnp.GetDigestPartitionsCount())},
		{Name: "HUMIO_LOG4J_CONFIGURATION", Value: "log4j2-json-stdout.xml"},
		{
			Name:  externalURLEnvVarName, // URL used by other Humio hosts.
			Value: fmt.Sprintf("%s://$(POD_NAME).%s.$(POD_NAMESPACE):$(HUMIO_PORT)", strings.ToLower(scheme), headlessServiceName(hnp.GetClusterName())),
		},
		{
			Name:  "HUMIO_JVM_LOG_OPTS",
			Value: "-Xlog:gc+jni=debug:stdout -Xlog:gc*:stdout:time,tags",
		},
		{
			Name:  "HUMIO_OPTS",
			Value: "-Dakka.log-config-on-start=on -Dlog4j2.formatMsgNoLookups=true",
		},
	}

	for _, defaultEnvVar := range envDefaults {
		envVars = hnp.AppendEnvVarToEnvVarsIfNotAlreadyPresent(envVars, defaultEnvVar)
	}

	// Allow overriding PUBLIC_URL. This may be useful when other methods of exposing the cluster are used other than
	// ingress
	if !EnvVarHasKey(envVars, "PUBLIC_URL") {
		// Only include the path suffix if it's non-root. It likely wouldn't harm anything, but it's unnecessary
		pathSuffix := ""
		if hnp.GetPath() != "/" {
			pathSuffix = hnp.GetPath()
		}
		if hnp.GetIngress().Enabled {
			envVars = hnp.AppendEnvVarToEnvVarsIfNotAlreadyPresent(envVars, corev1.EnvVar{
				Name:  "PUBLIC_URL", // URL used by users/browsers.
				Value: fmt.Sprintf("https://%s%s", hnp.GetHostname(), pathSuffix),
			})
		} else {
			envVars = hnp.AppendEnvVarToEnvVarsIfNotAlreadyPresent(envVars, corev1.EnvVar{
				Name:  "PUBLIC_URL", // URL used by users/browsers.
				Value: fmt.Sprintf("%s://$(THIS_POD_IP):$(HUMIO_PORT)%s", scheme, pathSuffix),
			})
		}
	}

	if hnp.GetPath() != "/" {
		envVars = hnp.AppendEnvVarToEnvVarsIfNotAlreadyPresent(envVars, corev1.EnvVar{
			Name:  "PROXY_PREFIX_URL",
			Value: hnp.GetPath(),
		})
	}

	return envVars
}

func (hnp *HumioNodePool) GetContainerSecurityContext() *corev1.SecurityContext {
	if hnp.humioNodeConfig.ContainerSecurityContext == nil {
		return &corev1.SecurityContext{
			AllowPrivilegeEscalation: helpers.BoolPtr(false),
			Privileged:               helpers.BoolPtr(false),
			ReadOnlyRootFilesystem:   helpers.BoolPtr(true),
			RunAsUser:                helpers.Int64Ptr(65534),
			RunAsNonRoot:             helpers.BoolPtr(true),
			Capabilities: &corev1.Capabilities{
				Add: []corev1.Capability{
					"SYS_NICE",
				},
				Drop: []corev1.Capability{
					capabilityDropAll,
				},
			},
		}
	}
	return hnp.humioNodeConfig.ContainerSecurityContext
}

func (hnp *HumioNodePool) GetNodePoolLabels() map[string]string {
	labels := hnp.GetCommonClusterLabels()
	labels[kubernetes.NodePoolLabelName] = hnp.GetNodePoolName()
	return labels
}

func (hnp *HumioNodePool) GetPodLabels() map[string]string {
	labels := hnp.GetNodePoolLabels()
	for k, v := range hnp.humioNodeConfig.PodLabels {
		if _, ok := labels[k]; !ok {
			labels[k] = v
		}
	}
	for _, feature := range hnp.GetNodePoolFeatureAllowedAPIRequestTypes() {
		if feature == NodePoolFeatureAllowedAPIRequestType {
			// TODO: Support should be added in the case additional node pool features are added. Currently we only
			// handle the case where NodePoolFeatureAllowedAPIRequestType is either set or unset (set to [] or [None]).
			// This perhaps should be migrated to a label like "humio.com/feature-feature-one" or
			// "humio.com/feature=feature-name-one=true", "humio.com/feature=feature-name-two=true", etc.
			labels[kubernetes.FeatureLabelName] = NodePoolFeatureAllowedAPIRequestType
		}
	}
	if hnp.workloadServicesEnabled {
		for _, wt := range hnp.GetWorkloadTypes() {
			labels[kubernetes.WorkloadTypeLabelPrefix+wt] = helpers.TrueStr
		}
	}
	return labels
}

// GetWorkloadTypes returns the workload types for this node pool.
// If WorkloadTypes is explicitly set, it returns that value.
// Otherwise, it auto-derives from NODE_ROLES:
//
//	all / "" / unset → ["digest", "ingest"]
//	httponly / ingestonly / lightweightingestonly → ["ingest"]
func (hnp *HumioNodePool) GetWorkloadTypes() []string {
	if hnp.humioNodeConfig.WorkloadTypes != nil {
		return *hnp.humioNodeConfig.WorkloadTypes
	}
	nodeRoles := EnvVarValue(hnp.GetEnvironmentVariables(), EnvVarNodeRoles)
	switch nodeRoles {
	case NodeRoleIngestOnly, NodeRoleLightweightIngestOnly, NodeRoleHTTPOnly:
		return []string{"ingest"}
	default:
		return []string{"digest", "ingest"}
	}
}

func (hnp *HumioNodePool) GetCommonClusterLabels() map[string]string {
	return kubernetes.LabelsForHumio(hnp.clusterName)
}

func (hnp *HumioNodePool) GetLabelsForSecret(secretName string) map[string]string {
	labels := hnp.GetCommonClusterLabels()
	labels[kubernetes.SecretNameLabelName] = secretName
	return labels
}

func (hnp *HumioNodePool) GetNodeCount() int {
	return int(resolveEffectiveNodeCount(hnp.humioNodeConfig.NodeCount, hnp.statusDesiredReplicas, hnp.humioNodeConfig.Autoscaling))
}

func (hnp *HumioNodePool) GetDataVolumePersistentVolumeClaimSpecTemplate(pvcName string) corev1.VolumeSource {
	if hnp.PVCsEnabled() {
		return corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
				ClaimName: pvcName,
			},
		}
	}
	return corev1.VolumeSource{}
}

func (hnp *HumioNodePool) GetDataVolumePersistentVolumeClaimSpecTemplateRAW() corev1.PersistentVolumeClaimSpec {
	return hnp.humioNodeConfig.DataVolumePersistentVolumeClaimSpecTemplate
}

func (hnp *HumioNodePool) DataVolumePersistentVolumeClaimSpecTemplateIsSetByUser() bool {
	return !reflect.DeepEqual(hnp.humioNodeConfig.DataVolumePersistentVolumeClaimSpecTemplate, corev1.PersistentVolumeClaimSpec{})
}

func (hnp *HumioNodePool) GetDataVolumePersistentVolumeClaimPolicy() humiov1alpha1.HumioPersistentVolumeClaimPolicy {
	if hnp.PVCsEnabled() {
		return hnp.humioNodeConfig.DataVolumePersistentVolumeClaimPolicy
	}
	return humiov1alpha1.HumioPersistentVolumeClaimPolicy{}
}

func (hnp *HumioNodePool) GetDataVolumeSource() corev1.VolumeSource {
	return hnp.humioNodeConfig.DataVolumeSource
}

func (hnp *HumioNodePool) GetPodAnnotations() map[string]string {
	return hnp.humioNodeConfig.PodAnnotations
}

func (hnp HumioNodePool) GetInitServiceAccountSecretName() string {
	return fmt.Sprintf("%s-%s", hnp.GetNodePoolName(), initServiceAccountSecretNameIdentifier)
}

func (hnp *HumioNodePool) GetInitServiceAccountName() string {
	if hnp.humioNodeConfig.InitServiceAccountName != "" {
		return hnp.humioNodeConfig.InitServiceAccountName
	}
	return fmt.Sprintf("%s-%s", hnp.GetNodePoolName(), initServiceAccountNameSuffix)
}

func (hnp *HumioNodePool) InitServiceAccountIsSetByUser() bool {
	return hnp.humioNodeConfig.InitServiceAccountName != ""
}

func (hnp *HumioNodePool) GetInitClusterRoleName() string {
	return fmt.Sprintf("%s-%s-%s", hnp.GetNamespace(), hnp.GetNodePoolName(), initClusterRoleSuffix)
}

func (hnp *HumioNodePool) GetInitClusterRoleBindingName() string {
	return fmt.Sprintf("%s-%s-%s", hnp.GetNamespace(), hnp.GetNodePoolName(), initClusterRoleBindingSuffix)
}

func (hnp *HumioNodePool) GetShareProcessNamespace() *bool {
	if hnp.humioNodeConfig.ShareProcessNamespace == nil {
		return helpers.BoolPtr(false)
	}
	return hnp.humioNodeConfig.ShareProcessNamespace
}

func (hnp *HumioNodePool) HumioServiceAccountIsSetByUser() bool {
	return hnp.humioNodeConfig.HumioServiceAccountName != ""
}

func (hnp *HumioNodePool) GetHumioServiceAccountName() string {
	if hnp.humioNodeConfig.HumioServiceAccountName != "" {
		return hnp.humioNodeConfig.HumioServiceAccountName
	}
	return fmt.Sprintf("%s-%s", hnp.GetNodePoolName(), HumioServiceAccountNameSuffix)
}

func (hnp *HumioNodePool) GetHumioServiceAccountAnnotations() map[string]string {
	return hnp.humioNodeConfig.HumioServiceAccountAnnotations
}

func (hnp *HumioNodePool) GetContainerReadinessProbe() *corev1.Probe {
	if hnp.humioNodeConfig.ContainerReadinessProbe != nil && (*hnp.humioNodeConfig.ContainerReadinessProbe == (corev1.Probe{})) {
		return nil
	}

	if hnp.humioNodeConfig.ContainerReadinessProbe == nil {
		probe := &corev1.Probe{
			ProbeHandler: corev1.ProbeHandler{
				HTTPGet: &corev1.HTTPGetAction{
					Path:   isNodeUpPath,
					Port:   intstr.IntOrString{IntVal: HumioPort},
					Scheme: hnp.GetProbeScheme(),
				},
			},
			InitialDelaySeconds: 30,
			PeriodSeconds:       5,
			TimeoutSeconds:      5,
			SuccessThreshold:    1,
			FailureThreshold:    10,
		}
		if helpers.UseDummyImage() {
			probe.InitialDelaySeconds = 0
		}
		return probe
	}
	return hnp.humioNodeConfig.ContainerReadinessProbe
}

func (hnp *HumioNodePool) GetContainerLivenessProbe() *corev1.Probe {
	if hnp.humioNodeConfig.ContainerLivenessProbe != nil && (*hnp.humioNodeConfig.ContainerLivenessProbe == (corev1.Probe{})) {
		return nil
	}

	if hnp.humioNodeConfig.ContainerLivenessProbe == nil {
		return &corev1.Probe{
			ProbeHandler: corev1.ProbeHandler{
				HTTPGet: &corev1.HTTPGetAction{
					Path:   isNodeUpPath,
					Port:   intstr.IntOrString{IntVal: HumioPort},
					Scheme: hnp.GetProbeScheme(),
				},
			},
			InitialDelaySeconds: 30,
			PeriodSeconds:       5,
			TimeoutSeconds:      5,
			SuccessThreshold:    1,
			FailureThreshold:    80,
		}
	}
	return hnp.humioNodeConfig.ContainerLivenessProbe
}

func (hnp *HumioNodePool) GetContainerStartupProbe() *corev1.Probe {
	if hnp.humioNodeConfig.ContainerStartupProbe != nil && (*hnp.humioNodeConfig.ContainerStartupProbe == (corev1.Probe{})) {
		return nil
	}

	if hnp.humioNodeConfig.ContainerStartupProbe == nil {
		return &corev1.Probe{
			ProbeHandler: corev1.ProbeHandler{
				HTTPGet: &corev1.HTTPGetAction{
					Path:   isNodeUpPath,
					Port:   intstr.IntOrString{IntVal: HumioPort},
					Scheme: hnp.GetProbeScheme(),
				},
			},
			PeriodSeconds:    5,
			TimeoutSeconds:   5,
			SuccessThreshold: 1,
			FailureThreshold: 120,
		}
	}
	return hnp.humioNodeConfig.ContainerStartupProbe
}

func (hnp *HumioNodePool) GetPodSecurityContext() *corev1.PodSecurityContext {
	if hnp.humioNodeConfig.PodSecurityContext == nil {
		return &corev1.PodSecurityContext{
			RunAsUser:    helpers.Int64Ptr(65534),
			RunAsNonRoot: helpers.BoolPtr(true),
			RunAsGroup:   helpers.Int64Ptr(0), // TODO: We probably want to move away from this.
			FSGroup:      helpers.Int64Ptr(0), // TODO: We probably want to move away from this.
		}
	}
	return hnp.humioNodeConfig.PodSecurityContext
}

func (hnp *HumioNodePool) GetAffinity() *corev1.Affinity {
	if hnp.humioNodeConfig.Affinity == (corev1.Affinity{}) {
		return &corev1.Affinity{
			NodeAffinity: &corev1.NodeAffinity{
				RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
					NodeSelectorTerms: []corev1.NodeSelectorTerm{
						{
							MatchExpressions: []corev1.NodeSelectorRequirement{
								{
									Key:      corev1.LabelArchStable,
									Operator: corev1.NodeSelectorOpIn,
									Values: []string{
										"amd64",
									},
								},
								{
									Key:      corev1.LabelOSStable,
									Operator: corev1.NodeSelectorOpIn,
									Values: []string{
										"linux",
									},
								},
							},
						},
					},
				},
			},
		}
	}
	return &hnp.humioNodeConfig.Affinity
}

func (hnp *HumioNodePool) GetSidecarContainers() []corev1.Container {
	return hnp.humioNodeConfig.SidecarContainers
}

func (hnp *HumioNodePool) GetExtraInitContainers() []corev1.Container {
	return hnp.humioNodeConfig.ExtraInitContainers
}

func (hnp *HumioNodePool) GetTolerations() []corev1.Toleration {
	return hnp.humioNodeConfig.Tolerations
}

// DNSPolicy returns the DNS policy for pods in this node pool.
// Returns empty string when unset, delegating DNS policy to Kubernetes defaults.
func (hnp *HumioNodePool) DNSPolicy() corev1.DNSPolicy {
	return hnp.humioNodeConfig.DNSPolicy
}

// DNSConfig returns the custom DNS configuration for pods in this node pool.
// Returns nil when unset.
func (hnp *HumioNodePool) DNSConfig() *corev1.PodDNSConfig {
	return hnp.humioNodeConfig.DNSConfig
}

func (hnp *HumioNodePool) GetTopologySpreadConstraints() []corev1.TopologySpreadConstraint {
	return hnp.humioNodeConfig.TopologySpreadConstraints
}

func (hnp *HumioNodePool) GetResources() corev1.ResourceRequirements {
	return hnp.humioNodeConfig.Resources
}

func (hnp *HumioNodePool) GetExtraKafkaConfigs() string {
	return hnp.humioNodeConfig.ExtraKafkaConfigs
}

func (hnp *HumioNodePool) GetExtraKafkaConfigsConfigMapName() string {
	return fmt.Sprintf("%s-%s", hnp.GetNodePoolName(), extraKafkaConfigsConfigMapNameSuffix)
}

func (hnp *HumioNodePool) ShouldUseExtraKafkaConfigsFile() bool {
	if hnp.GetExtraKafkaConfigs() == "" {
		return false
	}

	humioVersion := HumioVersionFromString(hnp.GetImage())
	if ok, _ := humioVersion.AtLeast(HumioVersionExtraKafkaConfigsRemoved); ok {
		return false // Don't use for LogScale 1.225.0+ (prevents startup failure)
	}

	return true // Use for LogScale < 1.225.0
}

// transformPropertyNameToEnvVarName converts a Kafka property name to a KAFKA_COMMON_* environment variable name.
// Examples:
//   - security.protocol → KAFKA_COMMON_SECURITY_PROTOCOL
//   - ssl.truststore.location → KAFKA_COMMON_SSL_TRUSTSTORE_LOCATION
//   - bootstrap.servers → KAFKA_COMMON_BOOTSTRAP_SERVERS
func transformPropertyNameToEnvVarName(propertyKey string) string {
	// Uppercase the entire key
	upper := strings.ToUpper(propertyKey)
	// Replace dots with underscores
	withUnderscores := strings.ReplaceAll(upper, ".", "_")
	// Add KAFKA_COMMON_ prefix
	return fmt.Sprintf("KAFKA_COMMON_%s", withUnderscores)
}

// parseExtraKafkaConfigsToEnvVars converts extraKafkaConfigs properties format (key=value per line)
// to KAFKA_COMMON_* environment variables for migration guidance.
// This function is based on normalizeKafkaProperties() from humioeventforwarder_controller.go
// but returns EnvVars instead of normalized string.
//
// DoS protection limits (same as event forwarder):
// - Max 1MB total length
// - Max 1000 properties
// - Max 256 bytes per key
// - Max 64KB per value
func parseExtraKafkaConfigsToEnvVars(properties string) ([]corev1.EnvVar, error) {
	if properties == "" {
		return []corev1.EnvVar{}, nil
	}

	// DoS protection: Check total length
	const maxPropertiesLength = 1024 * 1024 // 1MB
	const maxPropertiesCount = 1000
	const maxPropertyKeyLength = 256
	const maxPropertyValueLength = 65536 // 64KB

	if len(properties) > maxPropertiesLength {
		return nil, fmt.Errorf("properties exceed maximum length of %d bytes", maxPropertiesLength)
	}

	// Parse properties into a map
	propMap := make(map[string]string)

	for _, line := range strings.Split(properties, "\n") {
		// Handle different line ending formats (Windows \r\n -> Unix \n)
		line = strings.TrimRight(line, "\r")
		line = strings.TrimSpace(line)

		// Skip empty lines and comments
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		// Parse key=value
		parts := strings.SplitN(line, "=", 2)
		if len(parts) != 2 {
			// Skip invalid lines instead of failing - more user-friendly
			continue
		}

		key := strings.TrimSpace(parts[0])
		value := strings.TrimSpace(parts[1])

		if key == "" {
			continue
		}

		// DoS protection: Check key and value lengths
		if len(key) > maxPropertyKeyLength {
			return nil, fmt.Errorf("property key too long: %d bytes (max %d)", len(key), maxPropertyKeyLength)
		}
		if len(value) > maxPropertyValueLength {
			return nil, fmt.Errorf("property value for key %s too long: %d bytes (max %d)",
				key, len(value), maxPropertyValueLength)
		}

		// Note: If duplicate keys exist, last value wins
		propMap[key] = value
	}

	// DoS protection: Check total property count
	if len(propMap) > maxPropertiesCount {
		return nil, fmt.Errorf("too many properties: %d (max %d)", len(propMap), maxPropertiesCount)
	}

	// Sort keys for consistent output
	keys := make([]string, 0, len(propMap))
	for k := range propMap {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	// Build environment variables
	envVars := make([]corev1.EnvVar, 0, len(keys))
	for _, k := range keys {
		envVars = append(envVars, corev1.EnvVar{
			Name:  transformPropertyNameToEnvVarName(k),
			Value: propMap[k],
		})
	}

	return envVars, nil
}

// validateExtraKafkaConfigsForVersion returns an error if extraKafkaConfigs is set
// with LogScale 1.225.0+. The error message contains suggested environment variables
// in YAML format for easy migration.
func (hnp *HumioNodePool) validateExtraKafkaConfigsForVersion() error {
	if hnp.GetExtraKafkaConfigs() == "" {
		return nil
	}

	humioVersion := HumioVersionFromString(hnp.GetImage())
	if ok, _ := humioVersion.AtLeast(HumioVersionExtraKafkaConfigsRemoved); !ok {
		return nil // Still supported for < 1.225.0
	}

	// Version is 1.225.0+ and extraKafkaConfigs is set - return error with migration instructions
	convertedEnvVars, err := parseExtraKafkaConfigsToEnvVars(hnp.GetExtraKafkaConfigs())
	if err != nil {
		// If parsing fails, still return an error but with generic message
		return fmt.Errorf("extraKafkaConfigs is not supported in LogScale 1.225.0+. Failed to parse existing configuration for migration guidance: %w. Please migrate to environment variables manually. See release notes for operator 0.34.0 for more details", err)
	}

	if len(convertedEnvVars) == 0 {
		return fmt.Errorf("extraKafkaConfigs is not supported in LogScale 1.225.0+. Please remove extraKafkaConfigs from spec. See release notes for operator 0.34.0 for more details")
	}

	// Build a helpful error message with YAML-formatted environment variables
	var msg strings.Builder
	msg.WriteString("extraKafkaConfigs is not supported in LogScale 1.225.0+. Please migrate to environment variables.\n\n")
	msg.WriteString("Add these to spec.commonEnvironmentVariables:\n")
	for _, env := range convertedEnvVars {
		fmt.Fprintf(&msg, "- name: %s\n  value: %s\n", env.Name, env.Value)
	}
	msg.WriteString("\nThen remove spec.extraKafkaConfigs from your HumioCluster.\n")
	msg.WriteString("See release notes for operator 0.34.0 for more details.")

	return fmt.Errorf("%s", msg.String())
}

func (hnp *HumioNodePool) GetViewGroupPermissions() string {
	return hnp.viewGroupPermissions
}

func (hnp *HumioNodePool) GetViewGroupPermissionsConfigMapName() string {
	return fmt.Sprintf("%s-%s", hnp.GetClusterName(), viewGroupPermissionsConfigMapNameSuffix)
}

func (hnp *HumioNodePool) GetRolePermissions() string {
	return hnp.rolePermissions
}

func (hnp *HumioNodePool) GetRolePermissionsConfigMapName() string {
	return fmt.Sprintf("%s-%s", hnp.GetClusterName(), rolePermissionsConfigMapNameSuffix)
}

func (hnp *HumioNodePool) GetPath() string {
	if hnp.path != "" {
		if strings.HasPrefix(hnp.path, "/") {
			return hnp.path
		} else {
			return fmt.Sprintf("/%s", hnp.path)
		}
	}
	return "/"
}

func (hnp *HumioNodePool) GetHumioServiceLabels() map[string]string {
	return hnp.humioNodeConfig.HumioServiceLabels
}

func (hnp *HumioNodePool) GetTerminationGracePeriodSeconds() *int64 {
	if hnp.humioNodeConfig.TerminationGracePeriodSeconds == nil {
		return helpers.Int64Ptr(300)
	}
	return hnp.humioNodeConfig.TerminationGracePeriodSeconds
}

func (hnp *HumioNodePool) GetContainerLifecycle() *corev1.Lifecycle {
	return hnp.humioNodeConfig.ContainerLifecycle
}

func (hnp *HumioNodePool) GetIDPCertificateSecretName() string {
	if hnp.idpCertificateSecretName != "" {
		return hnp.idpCertificateSecretName
	}
	return fmt.Sprintf("%s-%s", hnp.GetClusterName(), idpCertificateSecretNameSuffix)
}

func (hnp *HumioNodePool) GetExtraHumioVolumeMounts() []corev1.VolumeMount {
	return hnp.humioNodeConfig.ExtraHumioVolumeMounts
}

func (hnp *HumioNodePool) GetExtraVolumes() []corev1.Volume {
	return hnp.humioNodeConfig.ExtraVolumes
}

func (hnp *HumioNodePool) GetHumioServiceAnnotations() map[string]string {
	return hnp.humioNodeConfig.HumioServiceAnnotations
}

func (hnp *HumioNodePool) GetHumioServicePort() int32 {
	if hnp.humioNodeConfig.HumioServicePort != 0 {
		return hnp.humioNodeConfig.HumioServicePort
	}
	return HumioPort
}

func (hnp *HumioNodePool) GetHumioESServicePort() int32 {
	if hnp.humioNodeConfig.HumioESServicePort != 0 {
		return hnp.humioNodeConfig.HumioESServicePort
	}
	return ElasticPort
}

func (hnp *HumioNodePool) GetServiceType() corev1.ServiceType {
	if hnp.humioNodeConfig.HumioServiceType != "" {
		return hnp.humioNodeConfig.HumioServiceType
	}
	return corev1.ServiceTypeClusterIP
}

func (hnp *HumioNodePool) GetServiceName() string {
	if hnp.nodePoolName == "" {
		return hnp.clusterName
	}
	return fmt.Sprintf("%s-%s", hnp.clusterName, hnp.nodePoolName)
}

func (hnp *HumioNodePool) NodePoolServiceEnabled() bool {
	if hnp.humioNodeConfig.EnableNodePoolService == nil {
		return true
	}
	return *hnp.humioNodeConfig.EnableNodePoolService
}

func (hnp *HumioNodePool) InitContainerDisabled() bool {
	return hnp.humioNodeConfig.DisableInitContainer
}

func (hnp *HumioNodePool) PVCsEnabled() bool {
	emptyPersistentVolumeClaimSpec := corev1.PersistentVolumeClaimSpec{}
	return !reflect.DeepEqual(hnp.humioNodeConfig.DataVolumePersistentVolumeClaimSpecTemplate, emptyPersistentVolumeClaimSpec)

}

func (hnp *HumioNodePool) TLSEnabled() bool {
	if hnp.tls == nil {
		return helpers.UseCertManager()
	}
	if hnp.tls.Enabled == nil {
		return helpers.UseCertManager()
	}

	return helpers.UseCertManager() && *hnp.tls.Enabled
}

func (hnp *HumioNodePool) GetTLSSpec() *humiov1alpha1.HumioClusterTLSSpec {
	return hnp.tls
}

func (hnp *HumioNodePool) GetProbeScheme() corev1.URIScheme {
	if !hnp.TLSEnabled() {
		return corev1.URISchemeHTTP
	}

	return corev1.URISchemeHTTPS
}

func (hnp *HumioNodePool) GetUpdateStrategy() *humiov1alpha1.HumioUpdateStrategy {
	defaultZoneAwareness := true
	defaultMaxUnavailable := intstr.FromInt32(1)

	if hnp.humioNodeConfig.UpdateStrategy != nil {
		if hnp.humioNodeConfig.UpdateStrategy.EnableZoneAwareness == nil {
			hnp.humioNodeConfig.UpdateStrategy.EnableZoneAwareness = &defaultZoneAwareness
		}

		if hnp.humioNodeConfig.UpdateStrategy.MaxUnavailable == nil {
			hnp.humioNodeConfig.UpdateStrategy.MaxUnavailable = &defaultMaxUnavailable
		}

		return hnp.humioNodeConfig.UpdateStrategy
	}

	return &humiov1alpha1.HumioUpdateStrategy{
		Type:                humiov1alpha1.HumioClusterUpdateStrategyReplaceAllOnUpdate,
		MinReadySeconds:     0,
		EnableZoneAwareness: &defaultZoneAwareness,
		MaxUnavailable:      &defaultMaxUnavailable,
	}
}

func (hnp *HumioNodePool) GetExpireAfter() *metav1.Duration {
	return hnp.humioNodeConfig.ExpireAfter
}

// expireAfterOrClusterDefault returns the per-nodePool override when set, else the cluster-wide
// spec.expireAfter. Without this fallback a top-level expireAfter is silently ignored for any
// pool defined under spec.nodePools[] — inconsistent with the "cluster-wide" docs contract.
func expireAfterOrClusterDefault(nodePool, cluster *metav1.Duration) *metav1.Duration {
	if nodePool != nil {
		return nodePool
	}
	return cluster
}

func (hnp *HumioNodePool) GetPriorityClassName() string {
	return hnp.humioNodeConfig.PriorityClassName
}

func (hnp *HumioNodePool) OkToDeletePvc() bool {
	return hnp.GetDataVolumePersistentVolumeClaimPolicy().ReclaimType == humiov1alpha1.HumioPersistentVolumeReclaimTypeOnNodeDelete
}

// GetNodePoolFeatureAllowedAPIRequestTypes returns the list of allowed API
// request type features for this node pool. When AllowedAPIRequestTypes is nil,
// ingest-only roles (ingestonly, lightweightingestonly) return an empty slice;
// all other roles return the default OperatorInternal feature.
func (hnp *HumioNodePool) GetNodePoolFeatureAllowedAPIRequestTypes() []string {
	if hnp.humioNodeConfig.NodePoolFeatures.AllowedAPIRequestTypes != nil {
		return *hnp.humioNodeConfig.NodePoolFeatures.AllowedAPIRequestTypes
	}

	nodeRoles := EnvVarValue(hnp.GetEnvironmentVariables(), EnvVarNodeRoles)
	if nodeRoles == NodeRoleIngestOnly || nodeRoles == NodeRoleLightweightIngestOnly {
		return []string{}
	}

	return []string{NodePoolFeatureAllowedAPIRequestType}
}

// GetDependencyCheckConfig returns the dependency check configuration
func (hnp *HumioNodePool) GetDependencyCheckConfig() *humiov1alpha1.DependencyCheckConfig {
	return hnp.humioNodeConfig.DependencyCheck
}

// DependencyCheckEnabled returns true if dependency checking is enabled
func (hnp *HumioNodePool) DependencyCheckEnabled() bool {
	if hnp.humioNodeConfig.DependencyCheck == nil {
		return false
	}
	enforcement := hnp.humioNodeConfig.DependencyCheck.Enforcement
	if enforcement == "" {
		enforcement = "required"
	}
	return enforcement != "disabled"
}

// AppendHumioContainerEnvVarToManagedFields merges the container into the managed fields for the node pool. for
// supported fields, see mergeContainers()
func (hnp *HumioNodePool) AppendHumioContainerEnvVarToManagedFields(envVar corev1.EnvVar) {
	hnp.managedFieldsTracker.Spec = *MergeContainerIntoPod(&hnp.managedFieldsTracker.Spec, corev1.Container{
		Name: HumioContainerName,
		Env:  []corev1.EnvVar{envVar},
	})
}

func (hnp *HumioNodePool) AppendEnvVarToEnvVarsIfNotAlreadyPresent(envVars []corev1.EnvVar, defaultEnvVar corev1.EnvVar) []corev1.EnvVar {
	for _, envVar := range envVars {
		if envVar.Name == defaultEnvVar.Name {
			return envVars
		}
	}
	// we are setting a default, which means the operator manages the environment variable
	hnp.AppendHumioContainerEnvVarToManagedFields(defaultEnvVar)
	return append(envVars, defaultEnvVar)
}

func (hnp *HumioNodePool) GetManagedFieldsPod(name string, namespace string) *corev1.Pod {
	return &corev1.Pod{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "v1",
			Kind:       "Pod",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Spec: hnp.managedFieldsTracker.Spec,
	}
}

// AddManagedFieldForContainer adds the managed field for the humio pod for the given container. this can be viewed
// by looking at the managed fields on the pod. e.g.
// kubectl get pod <pod name> -o jsonpath='{.metadata.managedFields}'
// most of the managed fields (with the exception to the main humio image) can be changed through operator upgrades
// and will not cause humio pod restarts. in these cases, a warning will be logged that describes the managed field
// and the diff which exists until the pods are recreated.
func (hnp *HumioNodePool) AddManagedFieldForContainer(container corev1.Container) {
	switch containerName := container.Name; containerName {
	case HumioContainerName:
		hnp.managedFieldsTracker.Spec = *MergeContainerIntoPod(&hnp.managedFieldsTracker.Spec, container)
	case InitContainerName:
		hnp.managedFieldsTracker.Spec = *MergeInitContainerIntoPod(&hnp.managedFieldsTracker.Spec, container)
	}
}

func certificateSecretNameOrDefault(hc *humiov1alpha1.HumioCluster) string {
	if hc.Spec.Ingress.SecretName != "" {
		return hc.Spec.Ingress.SecretName
	}
	return fmt.Sprintf("%s-certificate", hc.Name)
}

func esCertificateSecretNameOrDefault(hc *humiov1alpha1.HumioCluster) string {
	if hc.Spec.Ingress.ESSecretName != "" {
		return hc.Spec.Ingress.ESSecretName
	}
	return fmt.Sprintf("%s-es-certificate", hc.Name)
}

func ingressTLSOrDefault(hc *humiov1alpha1.HumioCluster) bool {
	if hc.Spec.Ingress.TLS == nil {
		return true
	}
	return *hc.Spec.Ingress.TLS
}

func humioHeadlessServiceAnnotationsOrDefault(hc *humiov1alpha1.HumioCluster) map[string]string {
	return hc.Spec.HumioHeadlessServiceAnnotations
}

func humioPathOrDefault(hc *humiov1alpha1.HumioCluster) string {
	if hc.Spec.Path != "" {
		if strings.HasPrefix(hc.Spec.Path, "/") {
			return hc.Spec.Path
		} else {
			return fmt.Sprintf("/%s", hc.Spec.Path)
		}
	}
	return "/"
}

func licenseSecretKeyRefOrDefault(hc *humiov1alpha1.HumioCluster) *corev1.SecretKeySelector {
	return hc.Spec.License.SecretKeyRef
}

func bootstrapTokenAutoCreateOrDefault(hc *humiov1alpha1.HumioCluster) bool {
	if hc.Spec.BootstrapToken == nil {
		return true
	}
	if hc.Spec.BootstrapToken.AutoCreate == nil {
		return true
	}
	return *hc.Spec.BootstrapToken.AutoCreate
}

type HumioNodePoolList struct {
	Items []*HumioNodePool
}

func (n *HumioNodePoolList) Filter(f func(*HumioNodePool) bool) []*HumioNodePool {
	var filteredNodePools []*HumioNodePool
	for _, nodePool := range n.Items {
		if f(nodePool) {
			filteredNodePools = append(filteredNodePools, nodePool)
		}
	}
	return filteredNodePools
}

func (n *HumioNodePoolList) Add(hnp *HumioNodePool) {
	n.Items = append(n.Items, hnp)
}

func NodePoolFilterHasNode(nodePool *HumioNodePool) bool {
	return nodePool.GetNodeCount() > 0
}

func NodePoolFilterDoesNotHaveNodes(nodePool *HumioNodePool) bool {
	return !NodePoolFilterHasNode(nodePool)
}

// NodePoolFilterIsConfigured returns true when the pool represents user intent:
// explicit pools from spec.NodePools (even at nodeCount 0), or the default
// cluster-level pool when nodeCount is explicitly set or autoscaling is
// configured. Returns false only for the phantom default pool that exists
// because getHumioNodePoolManagers always creates one — when the user has not
// set nodeCount and has not configured autoscaling, that pool carries no intent
// and must be excluded from reconcile loops that create or update status entries
// (the source of the empty-pool reconcile storm).
func NodePoolFilterIsConfigured(nodePool *HumioNodePool) bool {
	if nodePool.GetRawNodePoolName() != "" {
		return true
	}
	return nodePool.humioNodeConfig.NodeCount != nil || nodePool.humioNodeConfig.Autoscaling != nil
}

func MergeContainerIntoPod(podSpec *corev1.PodSpec, newContainer corev1.Container) *corev1.PodSpec {
	updatedPod := podSpec.DeepCopy()
	found := false
	for i := range updatedPod.Containers {
		if updatedPod.Containers[i].Name == newContainer.Name {
			mergeContainers(&newContainer, &updatedPod.Containers[i])
			found = true
			break
		}
	}
	if !found {
		updatedPod.Containers = append(updatedPod.Containers, newContainer)
	}
	return updatedPod
}

func MergeInitContainerIntoPod(podSpec *corev1.PodSpec, newContainer corev1.Container) *corev1.PodSpec {
	updatedPod := podSpec.DeepCopy()
	found := false
	for i := range updatedPod.InitContainers {
		if updatedPod.InitContainers[i].Name == newContainer.Name {
			mergeContainers(&newContainer, &updatedPod.InitContainers[i])
			found = true
			break
		}
	}
	if !found {
		updatedPod.InitContainers = append(updatedPod.InitContainers, newContainer)
	}
	return updatedPod
}

// mergeContainers merges the image and env vars from one container to another. currently this function contains the
// extent of the fields that are supported by the operator managed fields implementation. if we want to add more
// supported fields later, this is where it would happen as well as adding AddManagedFieldForContainer for each of the
// defaults that are set.
// additionally, support in the pod hasher under podHasherMinusManagedFields() will need to be updated to account for
// the new managed fields.
func mergeContainers(src, dest *corev1.Container) {
	if src.Image != "" {
		dest.Image = src.Image
	}
	mergeEnvironmentVariables(src, dest)
}

func mergeEnvironmentVariables(src, dest *corev1.Container) {
	if len(src.Env) == 0 {
		return
	}

	existingEnv := make(map[string]bool)
	for _, env := range dest.Env {
		existingEnv[env.Name] = true
	}

	for _, newEnv := range src.Env {
		if !existingEnv[newEnv.Name] {
			dest.Env = append(dest.Env, newEnv)
		}
	}
}
