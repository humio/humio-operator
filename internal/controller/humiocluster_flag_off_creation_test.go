package controller

import (
	"context"
	"testing"

	"github.com/go-logr/logr"
	humiov1alpha1 "github.com/humio/humio-operator/api/v1alpha1"
	"github.com/humio/humio-operator/internal/kubernetes"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// TestFlagOffCreationCountsHumioNodes covers the old pod creation path on a pool that still holds
// HumioNode records after enableHumioNodeCRs is turned off.
//
// A record has no pod for a moment while it replaces or repairs its pod. If the old path counts only
// pods, it sees the pool one short and builds an old pod. That pod can take the claim the record
// remembers. The record then refuses any other disk and waits for ever.
//
// The first case is the control: with no record, the same fixture does build a pod on the free claim.
// Without it, the second case could pass because the fixture cannot build a pod at all.
func TestFlagOffCreationCountsHumioNodes(t *testing.T) {
	const (
		clusterName     = "humiocluster"
		usedClaim       = "humiocluster-core-claim-used"
		rememberedClaim = "humiocluster-core-claim-remembered"
		spareClaim      = "humiocluster-core-claim-spare"
	)

	// Free claims are taken in name order, so the remembered claim is the one a careless search takes.
	tests := []struct {
		name            string
		nodeCount       int32
		withHumioNode   bool
		humioNodeHasPod bool
		wantNewClaim    string // "" means no pod may be built
	}{
		{name: "no record, the old path builds a pod on the first free claim",
			nodeCount: 2, withHumioNode: false, wantNewClaim: rememberedClaim},
		{name: "a record with no pod still counts as a node",
			nodeCount: 2, withHumioNode: true, wantNewClaim: ""},
		{name: "a short pool builds on a free claim, never on the one a record remembers",
			nodeCount: 3, withHumioNode: true, humioNodeHasPod: true, wantNewClaim: spareClaim},
		// The record is building its pod at the same moment. Both would pick a free claim from the same
		// pod list, so both could take the same claim, and two pods would write to one disk.
		{name: "a short pool builds nothing while a record has no pod",
			nodeCount: 3, withHumioNode: true, wantNewClaim: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, humiov1alpha1.AddToScheme(scheme))
			require.NoError(t, corev1.AddToScheme(scheme))

			hc := newCountingTestCluster(clusterName, tt.nodeCount)
			hc.Spec.OperatorFeatureFlags.EnableHumioNodeCRs = false
			hc.Spec.DisableInitContainer = true
			hc.Spec.DataVolumePersistentVolumeClaimSpecTemplate = corev1.PersistentVolumeClaimSpec{
				AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			}
			hnp := NewHumioNodeManagerFromHumioCluster(hc)

			oldPod := legacyPod("humiocluster-core-old", clusterName, hnp.GetNodePoolName())
			oldPod.Spec.Volumes = []corev1.Volume{{
				Name: HumioDataVolumeName,
				VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
					ClaimName: usedClaim,
				}},
			}}

			claim := func(name string) *corev1.PersistentVolumeClaim {
				return &corev1.PersistentVolumeClaim{
					ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: hc.Namespace, Labels: hnp.GetNodePoolLabels()},
					Status:     corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimPending},
				}
			}

			hashedTokenSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: clusterName + "-bootstrap-token", Namespace: hc.Namespace},
				Data:       map[string][]byte{"hashedToken": []byte("hashed")},
			}
			bootstrapToken := &humiov1alpha1.HumioBootstrapToken{
				ObjectMeta: metav1.ObjectMeta{
					Name: clusterName, Namespace: hc.Namespace,
					Labels: kubernetes.LabelsForHumioBootstrapToken(clusterName),
				},
				Status: humiov1alpha1.HumioBootstrapTokenStatus{
					State: humiov1alpha1.HumioBootstrapTokenStateReady,
					HashedTokenSecretKeyRef: humiov1alpha1.HumioHashedTokenSecretStatus{
						SecretKeyRef: &corev1.SecretKeySelector{
							LocalObjectReference: corev1.LocalObjectReference{Name: hashedTokenSecret.Name},
							Key:                  "hashedToken",
						},
					},
				},
			}

			objects := []client.Object{hc, oldPod, claim(usedClaim), claim(rememberedClaim), claim(spareClaim),
				hashedTokenSecret, bootstrapToken}
			if tt.withHumioNode {
				hn := existingHumioNode("humionode-replacing", clusterName, hnp.GetNodePoolName())
				hn.Status.Phase = humiov1alpha1.HumioNodePhaseReplacing
				hn.Status.VolumeClaimName = rememberedClaim
				objects = append(objects, hn)
			}
			if tt.humioNodeHasPod {
				recordPod := humioNodeOwnedPod("humiocluster-core-record", clusterName, hnp.GetNodePoolName(), "humionode-replacing")
				recordPod.Spec.Volumes = []corev1.Volume{{
					Name: HumioDataVolumeName,
					VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
						ClaimName: rememberedClaim,
					}},
				}}
				objects = append(objects, recordPod)
			}

			fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).
				WithStatusSubresource(&humiov1alpha1.HumioBootstrapToken{}).Build()
			reconciler := &HumioClusterReconciler{Client: fakeClient, Log: logr.Discard(), BaseLogger: logr.Discard()}

			_, err := reconciler.ensurePodsExist(context.Background(), hc, hnp)
			require.NoError(t, err)

			pods, err := kubernetes.ListPods(context.Background(), fakeClient, hc.Namespace, hnp.GetNodePoolLabels())
			require.NoError(t, err)
			var newClaims []string
			for idx := range pods {
				if pods[idx].Name != oldPod.Name && pods[idx].Name != "humiocluster-core-record" {
					newClaims = append(newClaims, dataVolumeClaimName(&pods[idx]))
				}
			}
			if tt.wantNewClaim == "" {
				assert.Empty(t, newClaims, "no pod may be built while a HumioNode accounts for the node")
			} else {
				assert.Equal(t, []string{tt.wantNewClaim}, newClaims, "exactly one pod, on this claim")
			}
		})
	}
}
