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
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	humiov1alpha1 "github.com/humio/humio-operator/api/v1alpha1"
	"github.com/humio/humio-operator/internal/kubernetes"
)

// New nodes of a pool join in batches. While any live record of the pool is still joining, no new
// record is made. These are plain go test functions; run them by name.

type batchRecord struct {
	phase       humiov1alpha1.HumioNodePhase
	replacing   bool
	terminating bool
}

func active(n int) []batchRecord {
	records := make([]batchRecord, n)
	for i := range records {
		records[i].phase = humiov1alpha1.HumioNodePhaseActive
	}
	return records
}

func TestBatchGate(t *testing.T) {
	activeN := func(n int, more ...batchRecord) []batchRecord { return append(active(n), more...) }
	tests := []struct {
		name       string
		nodeCount  int32
		batchSize  int32
		legacyPods int
		records    []batchRecord
		wantNew    int
	}{
		{"3 Active of 10 creates a batch of 2", 10, 0, 0, active(3), 2},
		{"a shortfall of 7 still creates only 2", 10, 2, 0, active(3), 2},
		{"2 Provisioning hold the pool", 10, 2, 0,
			activeN(3, batchRecord{phase: humiov1alpha1.HumioNodePhaseProvisioning},
				batchRecord{phase: humiov1alpha1.HumioNodePhaseProvisioning}), 0},
		{"5 Active of 10 creates 2", 10, 2, 0, active(5), 2},
		{"9 Active of 10 creates the last 1", 10, 2, 0, active(9), 1},
		{"a Replacing record holds the pool", 10, 2, 0,
			activeN(3, batchRecord{phase: humiov1alpha1.HumioNodePhaseReplacing}), 0},
		{"a record its reconciler has not seen holds the pool", 10, 2, 0, activeN(3, batchRecord{}), 0},
		{"legacy pods count in the total and never hold the pool", 6, 2, 2, active(1), 2},
		{"a terminating record neither counts nor holds the pool", 5, 2, 0,
			activeN(3, batchRecord{phase: humiov1alpha1.HumioNodePhaseRemoving, terminating: true}), 2},
		{"a batch size of 5 with a shortfall of 3 creates 3", 6, 5, 0, active(3), 3},
		{"a record that never becomes Active holds the pool for ever", 10, 2, 0,
			activeN(3, batchRecord{phase: humiov1alpha1.HumioNodePhaseProvisioning}), 0},
		{"an Active record that holds a replacement request holds the pool", 10, 2, 0,
			activeN(2, batchRecord{phase: humiov1alpha1.HumioNodePhaseActive, replacing: true}), 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hc := newCountingTestCluster(testClusterName, tt.nodeCount)
			hc.Spec.JoinBatchSize = tt.batchSize
			objects := []client.Object{hc}
			for i := 0; i < tt.legacyPods; i++ {
				objects = append(objects, legacyPod(fmt.Sprintf("legacy-%d", i), testClusterName, testClusterName))
			}
			before := 0
			for i, rec := range tt.records {
				hn := existingHumioNode(fmt.Sprintf("cr-%d", i), testClusterName, testClusterName)
				hn.Status.Phase = rec.phase
				if rec.replacing {
					hn.Annotations = map[string]string{ReplacePodAnnotation: "some-pod"}
				}
				if rec.terminating {
					now := metav1.NewTime(time.Unix(1_700_000_000, 0))
					hn.DeletionTimestamp = &now
					hn.Finalizers = []string{HumioNodeFinalizer}
				}
				objects = append(objects, hn)
				before++
			}
			c := fake.NewClientBuilder().WithScheme(humioNodeReconcileScheme(t)).WithObjects(objects...).Build()
			r := &HumioClusterReconciler{Client: c, Log: logr.Discard()}

			start := time.Now()
			_, err := r.ensureHumioNodesExist(context.Background(), hc, NewHumioNodeManagerFromHumioCluster(hc))
			require.NoError(t, err)
			assert.Less(t, time.Since(start), 2*time.Second,
				"the wait after creating a batch must expect the batch, not the whole node count")

			found, err := kubernetes.ListHumioNodes(context.Background(), c, testClusterNamespace,
				kubernetes.LabelsForHumioNode(testClusterName, testClusterName))
			require.NoError(t, err)
			assert.Len(t, found, before+tt.wantNew)
		})
	}
}

// A pool stored before joinBatchSize existed never received the CRD default. It still joins in
// batches of 2.
func TestBatchGateUsesTheDefaultForAnOldPool(t *testing.T) {
	hc := newCountingTestCluster(testClusterName, 10)
	c := fake.NewClientBuilder().WithScheme(humioNodeReconcileScheme(t)).WithObjects(hc).Build()
	r := &HumioClusterReconciler{Client: c, Log: logr.Discard()}

	_, err := r.ensureHumioNodesExist(context.Background(), hc, NewHumioNodeManagerFromHumioCluster(hc))
	require.NoError(t, err)

	found, err := kubernetes.ListHumioNodes(context.Background(), c, testClusterNamespace,
		kubernetes.LabelsForHumioNode(testClusterName, testClusterName))
	require.NoError(t, err)
	assert.Len(t, found, int(humiov1alpha1.DefaultJoinBatchSize))
}
