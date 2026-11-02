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

package kubernetes

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	humiov1alpha1 "github.com/humio/humio-operator/api/v1alpha1"
)

func humioNode(name, namespace string, labels map[string]string) *humiov1alpha1.HumioNode {
	return &humiov1alpha1.HumioNode{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels:    labels,
		},
	}
}

func TestListHumioNodes(t *testing.T) {
	scheme := runtime.NewScheme()
	assert.NoError(t, humiov1alpha1.AddToScheme(scheme))

	mainPool := LabelsForHumioNode("humiocluster", "humiocluster")
	ingestPool := LabelsForHumioNode("humiocluster", "humiocluster-ingest-only")

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(
			humioNode("main-aaaaaa", "logscale", mainPool),
			humioNode("main-bbbbbb", "logscale", mainPool),
			humioNode("ingest-cccccc", "logscale", ingestPool),
			// Same pool labels, different namespace: must not be returned.
			humioNode("main-dddddd", "other", mainPool),
			// No labels at all: must not match any selector.
			humioNode("unlabelled", "logscale", nil),
		).
		Build()

	ctx := context.Background()

	tests := []struct {
		name      string
		namespace string
		labels    client.MatchingLabels
		wantNames []string
	}{
		{
			name:      "one pool in one namespace",
			namespace: "logscale",
			labels:    mainPool,
			wantNames: []string{"main-aaaaaa", "main-bbbbbb"},
		},
		{
			name:      "a second pool in the same namespace is separate",
			namespace: "logscale",
			labels:    ingestPool,
			wantNames: []string{"ingest-cccccc"},
		},
		{
			name:      "cluster-wide labels span both pools but not the other namespace",
			namespace: "logscale",
			labels:    MatchingLabelsForHumio("humiocluster"),
			wantNames: []string{"ingest-cccccc", "main-aaaaaa", "main-bbbbbb"},
		},
		{
			name:      "a pool with no CRs returns empty, not an error",
			namespace: "logscale",
			labels:    LabelsForHumioNode("humiocluster", "humiocluster-absent"),
			wantNames: []string{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			found, err := ListHumioNodes(ctx, fakeClient, tt.namespace, tt.labels)
			assert.NoError(t, err)

			gotNames := make([]string, 0, len(found))
			for _, hn := range found {
				gotNames = append(gotNames, hn.Name)
			}
			assert.ElementsMatch(t, tt.wantNames, gotNames)
		})
	}
}

// TestLabelsForHumioNodeMatchesPoolLabels checks that a HumioNode CR and a pod in the same pool
// match one selector. GetNodePoolLabels is in the controller package, so this test checks the
// labels it is built from: LabelsForHumio(clusterName) plus NodePoolLabelName. If they differ,
// the count of pods plus CRs splits.
func TestLabelsForHumioNodeMatchesPoolLabels(t *testing.T) {
	want := LabelsForHumio("humiocluster")
	want[NodePoolLabelName] = "humiocluster-ingest-only"

	assert.Equal(t, want, LabelsForHumioNode("humiocluster", "humiocluster-ingest-only"))
}
