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
	"errors"
	"testing"

	"github.com/go-logr/logr"
	humioapi "github.com/humio/humio-operator/internal/api"

	"github.com/stretchr/testify/assert"

	"github.com/humio/humio-operator/internal/api/humiographql"
	"github.com/humio/humio-operator/internal/humio"
)

// The safety rule decides whether LogScale has finished moving a node's data away.
//
// The rule lives in one place with two callers. Two rules that disagree could each remove a node
// the other calls unsafe. The check has two parts: a cheap read, then a call that forces LogScale
// to recompute its cached statistics. The cheap read alone can report a node safe while it still holds data.
//
// These are plain go test functions. Other files in this package call RunSpecs, so run them by name.

func TestNodeCanBeSafelyUnregistered(t *testing.T) {
	const vhost = 7

	for _, tc := range []struct {
		name string
		// safe sets every blocking reason at once: LogScale reports either "nothing blocks removal" or "everything does".
		safe  bool
		nodes []humiographql.GetClusterClusterNodesClusterNode
		want  bool
	}{
		{
			name:  "no reason blocks removal, so the node is safe",
			safe:  true,
			nodes: []humiographql.GetClusterClusterNodesClusterNode{{Id: vhost}},
			want:  true,
		},
		{
			name:  "the node still holds data, so it is not safe",
			safe:  false,
			nodes: []humiographql.GetClusterClusterNodesClusterNode{{Id: vhost}},
			want:  false,
		},
		{
			// A node absent from the list must not read as safe. LogScale cannot see the node, so it cannot say the node is unsafe.
			// Treating a missing node as "no reason blocks it" can unregister a node whose data exists nowhere else.
			name:  "the node is not in the list at all, so it is not safe",
			safe:  true,
			nodes: []humiographql.GetClusterClusterNodesClusterNode{{Id: 99}},
			want:  false,
		},
		{
			name:  "LogScale reports an empty cluster, so nothing is safe",
			safe:  true,
			nodes: nil,
			want:  false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mockClient := humio.NewMockClient()
			mockClient.Eviction.Nodes = tc.nodes
			mockClient.Eviction.CanBeSafelyUnregistered = tc.safe

			got, err := nodeCanBeSafelyUnregistered(context.Background(), mockClient, nil, vhost)
			assert.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

// TestNodeCanBeSafelyUnregisteredSendsOneCheckPerCall checks that each call sends one check.
//
// The HumioNode reconciler has one worker. Retrying the two reads many times with no pause would
// stop every other node's removal. The rule asks once and lets the caller come back later.
func TestNodeCanBeSafelyUnregisteredSendsOneCheckPerCall(t *testing.T) {
	mockClient := humio.NewMockClient()
	mockClient.Eviction.Nodes = []humiographql.GetClusterClusterNodesClusterNode{{Id: 7}}
	// Not safe: this is the case that could retry. A safe node returns on the first attempt, so it cannot tell the two apart.
	mockClient.Eviction.CanBeSafelyUnregistered = false

	got, err := nodeCanBeSafelyUnregistered(context.Background(), mockClient, nil, 7)
	assert.NoError(t, err)
	assert.False(t, got)

	assert.Equal(t, 1, mockClient.Eviction.EvictionStatusReads,
		"one call must ask LogScale once; retrying here blocks every other node's removal")
}

// TestNodeCanBeSafelyUnregisteredForcesARefreshBeforeSayingYes guards against data loss.
//
// GetEvictionStatus reads cached figures, so it can report a node safe while that node holds the only copy of a segment.
// Only the answer after RefreshClusterManagementStats may be trusted.
//
// The test needs a counter. The two eviction reads agree in this double, so the return value cannot tell
// "cheap read only" from "cheap read then refresh".
func TestNodeCanBeSafelyUnregisteredForcesARefreshBeforeSayingYes(t *testing.T) {
	mockClient := humio.NewMockClient()
	mockClient.Eviction.Nodes = []humiographql.GetClusterClusterNodesClusterNode{{Id: 7}}
	mockClient.Eviction.CanBeSafelyUnregistered = true

	got, err := nodeCanBeSafelyUnregistered(context.Background(), mockClient, nil, 7)
	assert.NoError(t, err)
	assert.True(t, got)

	assert.Equal(t, 1, mockClient.Eviction.RefreshCalls,
		"the cheap read is not enough: its cached figures can call a node safe while it still holds "+
			"the only copy of a segment")
}

// TestNodeCanBeSafelyUnregisteredSkipsTheRefreshWhenTheCheapReadSaysNo keeps the expensive call off every poll.
//
// A drain polls this rule until the node is safe. A refresh on every poll forces a recompute in LogScale each time,
// and the answer cannot change while a blocking reason stands.
func TestNodeCanBeSafelyUnregisteredSkipsTheRefreshWhenTheCheapReadSaysNo(t *testing.T) {
	mockClient := humio.NewMockClient()
	mockClient.Eviction.Nodes = []humiographql.GetClusterClusterNodesClusterNode{{Id: 7}}
	mockClient.Eviction.CanBeSafelyUnregistered = false

	got, err := nodeCanBeSafelyUnregistered(context.Background(), mockClient, nil, 7)
	assert.NoError(t, err)
	assert.False(t, got)

	assert.Zero(t, mockClient.Eviction.RefreshCalls,
		"a blocking reason already settles it, so the expensive call must not run")
}

// refreshFailsOnce fails the first forced refresh and answers every later one.
type refreshFailsOnce struct {
	*humio.MockClientConfig
	failed bool
}

func (c *refreshFailsOnce) RefreshClusterManagementStats(ctx context.Context, client *humioapi.Client, vhost int) (*humiographql.RefreshClusterManagementStatsResponse, error) {
	if !c.failed {
		c.failed = true
		return nil, errors.New("refresh failed")
	}
	return c.MockClientConfig.RefreshClusterManagementStats(ctx, client, vhost)
}

// TestCheckEvictionStatusForPodPollsAgainAfterAFailedRefresh keeps the legacy downscale as it is with
// the HumioNode flag off. One failed refresh counts as "not safe yet", and the loop asks again. If it
// returns the error, one failed call ends the reconcile pass and stops the scale-down.
func TestCheckEvictionStatusForPodPollsAgainAfterAFailedRefresh(t *testing.T) {
	mockClient := humio.NewMockClient()
	mockClient.Eviction.Nodes = []humiographql.GetClusterClusterNodesClusterNode{{Id: 7}}
	mockClient.Eviction.CanBeSafelyUnregistered = true
	r := &HumioClusterReconciler{HumioClient: &refreshFailsOnce{MockClientConfig: mockClient}, Log: logr.Discard()}

	got, err := r.checkEvictionStatusForPod(context.Background(), nil, 7)
	assert.NoError(t, err, "a failed refresh must not end the legacy downscale")
	assert.True(t, got)
}
