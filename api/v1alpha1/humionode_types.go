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

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// HumioNodePhase represents the lifecycle phase of a HumioNode.
type HumioNodePhase string

// Eviction strategies that HumioNodeConfig.EvictionStrategy and HumioNodeSpec.EvictionStrategy accept.
const (
	// HumioNodeEvictionStrategyImmediate deletes the pod at once and does not tell LogScale.
	// Operator versions before the eviction strategy field behave this way.
	HumioNodeEvictionStrategyImmediate = "Immediate"
	// HumioNodeEvictionStrategyDrainTimeout waits DrainTimeoutSeconds and then deletes the pod.
	// It does not hand off partitions.
	HumioNodeEvictionStrategyDrainTimeout = "DrainTimeout"
	// HumioNodeEvictionStrategyDrain asks LogScale to evict the node and waits until LogScale reports
	// it safe to remove. Then it deletes the pod and unregisters the node. The wait has no time limit.
	HumioNodeEvictionStrategyDrain = "Drain"
)

// DefaultDrainTimeoutSeconds is the same value as the kubebuilder default of DrainTimeoutSeconds.
// Code uses it for specs that did not pass through the API server, which would apply the default.
const DefaultDrainTimeoutSeconds int32 = 300

// Join strategies, as accepted by HumioNodeConfig.JoinStrategy.
const (
	// HumioNodeJoinStrategyPodReady treats a node as joined when its containers are ready.
	HumioNodeJoinStrategyPodReady = "PodReady"
	// HumioNodeJoinStrategyTimeout treats a node as joined when its containers have stayed ready for
	// JoinTimeoutSeconds without a break.
	HumioNodeJoinStrategyTimeout = "Timeout"
)

// HumioNodeConditionJoined is true once the current pod has met its pool's join strategy. It belongs
// to one pod: a new pod sets it back to false, even one that reuses the old pod's name. A pod that
// joined stays joined while its containers go unready and ready again.
const HumioNodeConditionJoined = "Joined"

// Reasons of the Joined condition.
const (
	// HumioNodeJoinedReasonJoined means the current pod has met its pool's join strategy.
	HumioNodeJoinedReasonJoined = "Joined"
	// HumioNodeJoinedReasonJoining means the current pod has not met its pool's join strategy yet.
	HumioNodeJoinedReasonJoining = "Joining"
	// HumioNodeJoinedReasonNotJoining means the current pod is older than its start threshold and has
	// not joined. A NodeNotJoining Event is written when the reason changes to this one.
	HumioNodeJoinedReasonNotJoining = "NotJoining"
	// HumioNodeJoinedReasonGateNotWritable means the strategy is met, but the operator may not write
	// the pod's readiness mark, so the pod stays out of traffic.
	HumioNodeJoinedReasonGateNotWritable = "GateNotWritable"
)

// HumioNodeConditionNodeIdentified tells whether the operator knows the LogScale node number of the
// current pod. A pod that never answered holds no data, so its removal skips the drain. A pod that
// answered and is now unreachable may hold data, so its removal waits.
const HumioNodeConditionNodeIdentified = "NodeIdentified"

// Reasons of the NodeIdentified condition.
const (
	// HumioNodeIdentifiedReasonLearned means the current pod told the operator its node number.
	HumioNodeIdentifiedReasonLearned = "Learned"
	// HumioNodeIdentifiedReasonUnreachable means the current pod answered once and does not answer now.
	HumioNodeIdentifiedReasonUnreachable = "Unreachable"
	// HumioNodeIdentifiedReasonNotAnswered means the current pod has never answered.
	HumioNodeIdentifiedReasonNotAnswered = "NotAnswered"
)

// DefaultJoinBatchSize mirrors the kubebuilder default on JoinBatchSize, for pools that never passed
// through admission.
const DefaultJoinBatchSize int32 = 2

// The phases a HumioNode reports. The reconciler writes every one of them.
//
// A release can add a value to an enum in this file, but never remove one: stored objects may hold it.
const (
	// HumioNodePhaseProvisioning is set while the node is not serving as a joined node. That covers a node
	// with no pod yet, or no pool or cluster that matches it, and a pod that has not met the pool's join
	// strategy. It also covers a joined pod whose containers are not ready. The Joined condition's reason,
	// shown in the Joined column, says which.
	HumioNodePhaseProvisioning HumioNodePhase = "Provisioning"
	// HumioNodePhaseActive is set while the node has joined under its pool's join strategy and its pod's
	// containers are ready.
	HumioNodePhaseActive HumioNodePhase = "Active"
	// HumioNodePhaseRemoving is set once the HumioNode is being deleted and its eviction strategy is running.
	HumioNodePhaseRemoving HumioNodePhase = "Removing"
	// HumioNodePhaseUnregistering is set under Drain only, when LogScale reports the node safe to remove,
	// before the operator deletes the pod. If the pod is gone in this phase, the handoff finished: the
	// operator unregisters the node and releases the finalizer. If the pod is gone in Removing, somebody else
	// deleted it. The operator then releases the finalizer and does not unregister, because the node can hold
	// the only copy of a segment.
	HumioNodePhaseUnregistering HumioNodePhase = "Unregistering"
	// HumioNodePhaseReplacing is set while this node deletes and rebuilds its own pod, because the settings or
	// the age of the pod no longer match the pool. The phase is for display only. The limit on replacements in
	// a pool reads the humio.com/replace-pod annotation, which HumioCluster writes before this phase exists.
	HumioNodePhaseReplacing HumioNodePhase = "Replacing"
)

// HumioNodeSpec defines the desired state of a HumioNode.
type HumioNodeSpec struct {
	// ClusterName is the name of the owning HumioCluster (same namespace). It cannot change.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="clusterName is immutable"
	ClusterName string `json:"clusterName"`
	// NodePoolName is the full name of the node pool this node belongs to. It is the cluster name
	// for the default pool, and "<cluster>-<pool>" for a named pool. This is the value of the
	// "humio.com/node-pool" label on the pod. A pool suffix or an empty value matches no pool, and
	// the node stays in Provisioning. It cannot change.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="nodePoolName is immutable"
	NodePoolName string `json:"nodePoolName"`
	// EvictionStrategy is the eviction strategy of the pool. The operator copies it here when it creates
	// the HumioNode. A removal in progress then ends under the rules it started with, also after an
	// operator restart. A later change to the pool does not reach an existing HumioNode.
	//
	// The default is Immediate, but the pool field defaults to Drain. The operator always sets this
	// field, so the default applies only to a HumioNode that you create by hand. Such a node must not
	// wait without a time limit. Set evictionStrategy on the pool to choose what the operator nodes do.
	// +kubebuilder:validation:Enum=Immediate;DrainTimeout;Drain
	// +kubebuilder:default=Immediate
	EvictionStrategy string `json:"evictionStrategy,omitempty"`
	// DrainTimeoutSeconds is the time to wait when EvictionStrategy is DrainTimeout. The operator copies
	// it from the pool when it creates the node. A later change to the pool does not reach this node.
	// +kubebuilder:default=300
	// +kubebuilder:validation:Minimum=1
	DrainTimeoutSeconds int32 `json:"drainTimeoutSeconds,omitempty"`
}

// HumioNodeStatus defines the observed state of a HumioNode.
type HumioNodeStatus struct {
	// Phase is the current lifecycle phase.
	// +kubebuilder:validation:Enum=Provisioning;Active;Removing;Unregistering;Replacing
	Phase HumioNodePhase `json:"phase,omitempty"`
	// PodName is the name of the pod that this node owns. It is empty until the pod exists.
	PodName string `json:"podName,omitempty"`
	// VolumeClaimName is the PersistentVolumeClaim that the pod of this node mounts. The operator sets
	// it when it creates the pod. It stays empty for a pool that uses no claim.
	//
	// A rebuilt pod mounts the same claim. LogScale keeps the identity of a node on its disk, so a
	// pod with the same disk is the same node and keeps its data. A pod with a different disk is a new
	// node and has no data. Two pods on one claim corrupt its data, so the operator never takes a claim
	// that another pod holds. While a pod holds the claim, or the claim is being deleted, the node waits
	// and writes a warning.
	//
	// If the API server reports the claim as gone, its data is gone. The node then takes a free claim,
	// writes a VolumeClaimLost Event, and returns as a new LogScale node with no data.
	VolumeClaimName string `json:"volumeClaimName,omitempty"`
	// DrainStartedAt is the time when the HumioNode entered Removing. The operator sets it once. The
	// wait continues after an operator restart. A nil value on a terminating HumioNode means that the
	// removal has not started.
	DrainStartedAt *metav1.Time `json:"drainStartedAt,omitempty"`
	// NodeID is the LogScale node number of the current pod. The operator reads it from the Server
	// header of the pod's HTTP responses. A new pod resets it to zero, also on the same disk. Zero
	// means unknown, because LogScale numbers nodes from 1. The Drain strategy uses only this number.
	NodeID int32 `json:"nodeID,omitempty"`
	// JoinedAt is the time when this HumioNode first became Active. The operator never clears it. A
	// pod that never answered skips the drain only if this is unset, because a node that joined before
	// can have a new pod on its disk, with its data.
	JoinedAt *metav1.Time `json:"joinedAt,omitempty"`
	// Conditions holds the Joined and NodeIdentified conditions. See HumioNodeConditionJoined and
	// HumioNodeConditionNodeIdentified.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
	// ObservedGeneration is reserved. The operator does not set it, so it always reads 0. Do not use
	// it to detect stale status.
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Joined",type=string,JSONPath=`.status.conditions[?(@.type=="Joined")].reason`
// +kubebuilder:printcolumn:name="Pod",type=string,JSONPath=`.status.podName`
// +kubebuilder:printcolumn:name="Pool",type=string,JSONPath=`.spec.nodePoolName`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// HumioNode represents a single LogScale node and owns its pod lifecycle.
type HumioNode struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              HumioNodeSpec   `json:"spec"`
	Status            HumioNodeStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// HumioNodeList contains a list of HumioNode.
type HumioNodeList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []HumioNode `json:"items"`
}

func init() {
	SchemeBuilder.Register(&HumioNode{}, &HumioNodeList{})
}
