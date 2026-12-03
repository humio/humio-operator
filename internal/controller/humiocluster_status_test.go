package controller

import (
	"testing"

	humiov1alpha1 "github.com/humio/humio-operator/api/v1alpha1"
)

func Test_stateOptionList_Apply_preserves_autoscaling_fields(t *testing.T) {
	hc := &humiov1alpha1.HumioCluster{}

	inputStatus := humiov1alpha1.HumioNodePoolStatusList{
		{
			Name:                      "ingest",
			State:                     humiov1alpha1.HumioClusterStateRunning,
			DesiredReplicas:           5,
			CurrentReplicas:           3,
			Selector:                  "humio.com/node-pool=ingest",
			DesiredPodRevision:        2,
			DesiredPodHash:            "abc123",
			DesiredBootstrapTokenHash: "tok456",
		},
		{
			Name:            "query",
			State:           humiov1alpha1.HumioClusterStateRunning,
			DesiredReplicas: 4,
			CurrentReplicas: 4,
			Selector:        "humio.com/node-pool=query",
		},
	}

	opts := statusOptions().withNodePoolStatusList(inputStatus)
	for _, opt := range opts.Get() {
		opt.Apply(hc)
	}

	if len(hc.Status.NodePoolStatus) != 2 {
		t.Fatalf("expected 2 node pool statuses, got %d", len(hc.Status.NodePoolStatus))
	}

	tests := []struct {
		name                   string
		pool                   humiov1alpha1.HumioNodePoolStatus
		wantDesiredReplicas    int32
		wantCurrentReplicas    int32
		wantSelector           string
		wantDesiredPodRevision int
		wantDesiredPodHash     string
		wantBootstrapTokenHash string
	}{
		{
			name:                   "ingest pool preserves all fields",
			pool:                   hc.Status.NodePoolStatus[0],
			wantDesiredReplicas:    5,
			wantCurrentReplicas:    3,
			wantSelector:           "humio.com/node-pool=ingest",
			wantDesiredPodRevision: 2,
			wantDesiredPodHash:     "abc123",
			wantBootstrapTokenHash: "tok456",
		},
		{
			name:                "query pool preserves autoscaling fields",
			pool:                hc.Status.NodePoolStatus[1],
			wantDesiredReplicas: 4,
			wantCurrentReplicas: 4,
			wantSelector:        "humio.com/node-pool=query",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.pool.DesiredReplicas != tt.wantDesiredReplicas {
				t.Errorf("DesiredReplicas = %d, want %d", tt.pool.DesiredReplicas, tt.wantDesiredReplicas)
			}
			if tt.pool.CurrentReplicas != tt.wantCurrentReplicas {
				t.Errorf("CurrentReplicas = %d, want %d", tt.pool.CurrentReplicas, tt.wantCurrentReplicas)
			}
			if tt.pool.Selector != tt.wantSelector {
				t.Errorf("Selector = %q, want %q", tt.pool.Selector, tt.wantSelector)
			}
			if tt.pool.DesiredPodRevision != tt.wantDesiredPodRevision {
				t.Errorf("DesiredPodRevision = %d, want %d", tt.pool.DesiredPodRevision, tt.wantDesiredPodRevision)
			}
			if tt.pool.DesiredPodHash != tt.wantDesiredPodHash {
				t.Errorf("DesiredPodHash = %q, want %q", tt.pool.DesiredPodHash, tt.wantDesiredPodHash)
			}
			if tt.pool.DesiredBootstrapTokenHash != tt.wantBootstrapTokenHash {
				t.Errorf("DesiredBootstrapTokenHash = %q, want %q", tt.pool.DesiredBootstrapTokenHash, tt.wantBootstrapTokenHash)
			}
		})
	}
}

func Test_stateOption_Apply_append_preserves_autoscaling_fields(t *testing.T) {
	hc := &humiov1alpha1.HumioCluster{}

	opt := stateOption{
		nodePoolName:    "ingest",
		state:           humiov1alpha1.HumioClusterStateRunning,
		desiredReplicas: 7,
		currentReplicas: 5,
		selector:        "humio.com/node-pool=ingest",
	}
	opt.Apply(hc)

	if len(hc.Status.NodePoolStatus) != 1 {
		t.Fatalf("expected 1 node pool status entry, got %d", len(hc.Status.NodePoolStatus))
	}
	got := hc.Status.NodePoolStatus[0]
	if got.DesiredReplicas != 7 {
		t.Errorf("DesiredReplicas = %d, want 7", got.DesiredReplicas)
	}
	if got.CurrentReplicas != 5 {
		t.Errorf("CurrentReplicas = %d, want 5", got.CurrentReplicas)
	}
	if got.Selector != "humio.com/node-pool=ingest" {
		t.Errorf("Selector = %q, want %q", got.Selector, "humio.com/node-pool=ingest")
	}
}
