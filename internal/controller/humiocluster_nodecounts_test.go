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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	humiov1alpha1 "github.com/humio/humio-operator/api/v1alpha1"
)

// The per-pool counts of HumioNodes by state. These are plain go test functions; run them by name.

func countTestNode(phase humiov1alpha1.HumioNodePhase, replacing, terminating bool) humiov1alpha1.HumioNode {
	hn := humiov1alpha1.HumioNode{Status: humiov1alpha1.HumioNodeStatus{Phase: phase}}
	if replacing {
		hn.Annotations = map[string]string{ReplacePodAnnotation: "some-pod"}
	}
	if terminating {
		now := metav1.NewTime(time.Unix(1_700_000_000, 0))
		hn.DeletionTimestamp = &now
	}
	return hn
}

// Each record lands in exactly one count, and the first rule that matches wins.
func TestCountHumioNodesByState(t *testing.T) {
	tests := []struct {
		name string
		node humiov1alpha1.HumioNode
		want humioNodeCounts
	}{
		{"terminating and still holding a replacement request is removing only",
			countTestNode(humiov1alpha1.HumioNodePhaseRemoving, true, true), humioNodeCounts{removing: 1}},
		{"live with a replacement request is replacing, whatever its phase",
			countTestNode(humiov1alpha1.HumioNodePhaseActive, true, false), humioNodeCounts{replacing: 1}},
		{"Active with no request is joined",
			countTestNode(humiov1alpha1.HumioNodePhaseActive, false, false), humioNodeCounts{joined: 1}},
		{"Provisioning is joining",
			countTestNode(humiov1alpha1.HumioNodePhaseProvisioning, false, false), humioNodeCounts{joining: 1}},
		{"an empty phase is joining",
			countTestNode("", false, false), humioNodeCounts{joining: 1}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, countHumioNodesByState([]humiov1alpha1.HumioNode{tt.node}))
		})
	}

	all := []humiov1alpha1.HumioNode{
		countTestNode(humiov1alpha1.HumioNodePhaseActive, false, false),
		countTestNode(humiov1alpha1.HumioNodePhaseActive, false, false),
		countTestNode(humiov1alpha1.HumioNodePhaseProvisioning, false, false),
		countTestNode(humiov1alpha1.HumioNodePhaseReplacing, true, false),
		countTestNode(humiov1alpha1.HumioNodePhaseRemoving, false, true),
	}
	got := countHumioNodesByState(all)
	assert.Equal(t, humioNodeCounts{joined: 2, joining: 1, replacing: 1, removing: 1}, got)
	assert.Equal(t, len(all), int(got.joined+got.joining+got.replacing+got.removing),
		"the four counts add up to the pool's records")
}

// The counts fill entries that already exist and never add or remove one.
func TestHumioNodeCountsFillExistingEntriesOnly(t *testing.T) {
	hc := &humiov1alpha1.HumioCluster{Status: humiov1alpha1.HumioClusterStatus{
		NodePoolStatus: humiov1alpha1.HumioNodePoolStatusList{
			{Name: "main", HumioNodesJoined: 9},
			{Name: "empty"},
		},
	}}

	humioNodeCountsOption{counts: map[string]humioNodeCounts{
		"main":    {joined: 2, joining: 1},
		"empty":   {removing: 1},
		"no-such": {joined: 5},
	}}.Apply(hc)

	assert.Len(t, hc.Status.NodePoolStatus, 2, "a pool with no entry gets none")
	assert.Equal(t, int32(2), hc.Status.NodePoolStatus[0].HumioNodesJoined)
	assert.Equal(t, int32(1), hc.Status.NodePoolStatus[0].HumioNodesJoining)
	assert.Equal(t, int32(1), hc.Status.NodePoolStatus[1].HumioNodesRemoving,
		"a 0-count pool keeps its entry and shows its removals")

	humioNodeCountsOption{counts: map[string]humioNodeCounts{}}.Apply(hc)
	assert.Equal(t, int32(0), hc.Status.NodePoolStatus[0].HumioNodesJoined,
		"a pool with no records left reads zero, not its old count")
}
