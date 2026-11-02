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

	humiov1alpha1 "github.com/humio/humio-operator/api/v1alpha1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// MaxHumioNodeNameLength is the longest name of a HumioNode CR. It is the 63-character limit of a
// label value, not the 253-character limit of an object name, because createPod copies the CR name
// into the HumioNodeLabelName label of the pod (internal/controller/node_pod_construction.go).
// A longer name passes at CR creation and fails later, when the pod is admitted.
//
// The name is <nodePoolName>-<RandomString()>, so the pool name must leave room for the dash and the
// suffix. A pool name that fits a HumioCluster pod can be too long for a HumioNode CR.
const MaxHumioNodeNameLength = 63

// LabelsForHumioNode returns the labels of a HumioNode CR, so that CRs can be listed per pool like
// pods.
//
// It returns the same set as MatchingLabelsForHumioNodePool. A CR and a pod of one pool must answer
// to one label selector. If the two label sets differ, one search returns too few nodes and the pool
// count is wrong.
func LabelsForHumioNode(clusterName, nodePoolName string) map[string]string {
	return MatchingLabelsForHumioNodePool(clusterName, nodePoolName)
}

// ListHumioNodes returns all HumioNodes in a given namespace which match the label selector.
func ListHumioNodes(ctx context.Context, c client.Client, humioClusterNamespace string, matchingLabels client.MatchingLabels) ([]humiov1alpha1.HumioNode, error) {
	var foundHumioNodeList humiov1alpha1.HumioNodeList
	err := c.List(ctx, &foundHumioNodeList, client.InNamespace(humioClusterNamespace), matchingLabels)
	if err != nil {
		return nil, err
	}

	return foundHumioNodeList.Items, nil
}
