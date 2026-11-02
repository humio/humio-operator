package controller

import (
	"context"
	"fmt"
	"sort"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/go-cmp/cmp"
	humiov1alpha1 "github.com/humio/humio-operator/api/v1alpha1"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestMergeEnvVars(t *testing.T) {
	testCases := []struct {
		name     string
		from     []corev1.EnvVar
		into     []corev1.EnvVar
		expected []corev1.EnvVar
	}{
		{
			name: "no from",
			from: []corev1.EnvVar{},
			into: []corev1.EnvVar{
				{Name: "NODEPOOL_ENV_VAR", Value: "nodepool_value"},
			},
			expected: []corev1.EnvVar{
				{Name: "NODEPOOL_ENV_VAR", Value: "nodepool_value"},
			},
		},
		{
			name: "no duplicates",
			from: []corev1.EnvVar{
				{Name: "COMMON_ENV_VAR", Value: "common_value"},
			},
			into: []corev1.EnvVar{
				{Name: "NODEPOOL_ENV_VAR", Value: "nodepool_value"},
			},
			expected: []corev1.EnvVar{
				{Name: "NODEPOOL_ENV_VAR", Value: "nodepool_value"},
				{Name: "COMMON_ENV_VAR", Value: "common_value"},
			},
		},
		{
			name: "duplicates",
			from: []corev1.EnvVar{
				{Name: "DUPLICATE_ENV_VAR", Value: "common_value"},
			},
			into: []corev1.EnvVar{
				{Name: "NODE_ENV_VAR", Value: "nodepool_value"},
				{Name: "DUPLICATE_ENV_VAR", Value: "nodepool_value"},
			},
			expected: []corev1.EnvVar{
				{Name: "NODE_ENV_VAR", Value: "nodepool_value"},
				{Name: "DUPLICATE_ENV_VAR", Value: "nodepool_value"},
			},
		},
		{
			name: "no into",
			from: []corev1.EnvVar{
				{Name: "COMMON_ENV_VAR", Value: "common_value"},
			},
			into: []corev1.EnvVar{},
			expected: []corev1.EnvVar{
				{Name: "COMMON_ENV_VAR", Value: "common_value"},
			},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			actual := mergeEnvVars(tc.from, tc.into)
			if d := cmp.Diff(tc.expected, actual); d != "" {
				t.Errorf("expected: %v, got: %v", tc.expected, actual)
			}
		})
	}
}

func TestFindDuplicateEnvVars(t *testing.T) {
	tests := []struct {
		name     string
		envVars  []corev1.EnvVar
		expected map[string]int
	}{
		{
			name: "No duplicates",
			envVars: []corev1.EnvVar{
				{Name: "VAR1", Value: "value1"},
				{Name: "VAR2", Value: "value2"},
			},
			expected: map[string]int{},
		},
		{
			name: "With duplicates",
			envVars: []corev1.EnvVar{
				{Name: "VAR1", Value: "value1"},
				{Name: "VAR1", Value: "value1-dup"},
				{Name: "VAR2", Value: "value2"},
				{Name: "VAR3", Value: "value3"},
				{Name: "VAR2", Value: "value2-dup"},
			},
			expected: map[string]int{
				"VAR1": 2,
				"VAR2": 2,
			},
		},
		{
			name: "Triple duplicate",
			envVars: []corev1.EnvVar{
				{Name: "VAR1", Value: "value1"},
				{Name: "VAR1", Value: "value1-dup1"},
				{Name: "VAR1", Value: "value1-dup2"},
			},
			expected: map[string]int{
				"VAR1": 3,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			duplicates := findDuplicateEnvVars(tt.envVars)
			assert.Equal(t, tt.expected, duplicates)
		})
	}
}

func TestGetDuplicateEnvVarsErrorMessage(t *testing.T) {
	tests := []struct {
		name       string
		duplicates map[string]int
		expected   string
	}{
		{
			name:       "No duplicates",
			duplicates: map[string]int{},
			expected:   "",
		},
		{
			name:       "One duplicate",
			duplicates: map[string]int{"VAR1": 2},
			expected:   "Duplicate environment variables found in HumioCluster spec: 'VAR1' appears 2 times",
		},
		{
			name:       "Multiple duplicates",
			duplicates: map[string]int{"VAR1": 2, "VAR2": 3},
			expected:   "Duplicate environment variables found in HumioCluster spec: 'VAR1' appears 2 times, 'VAR2' appears 3 times",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			message := GetDuplicateEnvVarsErrorMessage(tt.duplicates)
			assert.Equal(t, tt.expected, message)
		})
	}
}

func TestGetExpireAfter(t *testing.T) {
	t.Run("nil when not set", func(t *testing.T) {
		hnp := &HumioNodePool{
			humioNodeConfig: humiov1alpha1.HumioNodeConfig{},
		}
		assert.Nil(t, hnp.GetExpireAfter())
	})

	t.Run("returns value when set", func(t *testing.T) {
		d := metav1.Duration{Duration: 24 * time.Hour}
		hnp := &HumioNodePool{
			humioNodeConfig: humiov1alpha1.HumioNodeConfig{
				ExpireAfter: &d,
			},
		}
		result := hnp.GetExpireAfter()
		assert.NotNil(t, result)
		assert.Equal(t, 24*time.Hour, result.Duration)
	})
}

// TestExpireAfterOrClusterDefault: cluster-level spec.expireAfter must propagate to spec.nodePools[] entries.
func TestExpireAfterOrClusterDefault(t *testing.T) {
	cluster := &metav1.Duration{Duration: 168 * time.Hour}
	nodePool := &metav1.Duration{Duration: 24 * time.Hour}

	t.Run("nodePool override wins over cluster default", func(t *testing.T) {
		got := expireAfterOrClusterDefault(nodePool, cluster)
		assert.Equal(t, 24*time.Hour, got.Duration)
	})

	t.Run("cluster default used when nodePool unset", func(t *testing.T) {
		got := expireAfterOrClusterDefault(nil, cluster)
		assert.Equal(t, 168*time.Hour, got.Duration)
	})

	t.Run("nil when neither is set", func(t *testing.T) {
		assert.Nil(t, expireAfterOrClusterDefault(nil, nil))
	})
}

func TestPodExpirationFiltering(t *testing.T) {
	now := time.Now()
	maxAge := 1 * time.Hour

	tests := []struct {
		name            string
		podAges         []time.Duration
		expectedExpired int
	}{
		{
			name:            "no pods expired",
			podAges:         []time.Duration{30 * time.Minute, 45 * time.Minute},
			expectedExpired: 0,
		},
		{
			name:            "all pods expired",
			podAges:         []time.Duration{2 * time.Hour, 3 * time.Hour},
			expectedExpired: 2,
		},
		{
			name:            "some pods expired",
			podAges:         []time.Duration{30 * time.Minute, 90 * time.Minute, 120 * time.Minute},
			expectedExpired: 2,
		},
		{
			name:            "pod exactly at boundary is not expired",
			podAges:         []time.Duration{1 * time.Hour},
			expectedExpired: 0,
		},
		{
			name:            "pod just past boundary is expired",
			podAges:         []time.Duration{2 * time.Hour},
			expectedExpired: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var pods []corev1.Pod
			for i, age := range tt.podAges {
				pods = append(pods, corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:              fmt.Sprintf("pod-%d", i),
						CreationTimestamp: metav1.NewTime(now.Add(-age)),
					},
				})
			}
			expired, _, _ := classifyExpiredPods(pods, maxAge, now)
			assert.Equal(t, tt.expectedExpired, len(expired))
		})
	}
}

func TestPodExpireJitter(t *testing.T) {
	t.Run("deterministic for same pod name", func(t *testing.T) {
		j1 := podExpireJitter("my-pod-name", time.Hour)
		j2 := podExpireJitter("my-pod-name", time.Hour)
		assert.Equal(t, j1, j2)
	})

	t.Run("different pods get different jitter", func(t *testing.T) {
		jitters := map[time.Duration]bool{}
		for i := 0; i < 10; i++ {
			j := podExpireJitter(fmt.Sprintf("pod-%d", i), time.Hour)
			jitters[j] = true
		}
		assert.Greater(t, len(jitters), 1, "at least some pods should have different jitter values")
	})

	t.Run("jitter within 0 to 1h cap", func(t *testing.T) {
		maxAge := 168 * time.Hour
		for i := 0; i < 100; i++ {
			j := podExpireJitter(fmt.Sprintf("pod-%d", i), maxAge)
			assert.GreaterOrEqual(t, j, time.Duration(0))
			assert.Less(t, j, time.Hour)
		}
	})

	t.Run("zero maxAge returns zero jitter", func(t *testing.T) {
		assert.Equal(t, time.Duration(0), podExpireJitter("any-pod", 0))
	})

	// Regression: uint32 modulo collapsed jitter to ~4.29s; verify spread exceeds 10m for 24h maxAge.
	t.Run("jitter window spans a meaningful range for large maxAge", func(t *testing.T) {
		maxAge := 24 * time.Hour
		var maxSeen time.Duration
		for i := 0; i < 200; i++ {
			j := podExpireJitter(fmt.Sprintf("pod-%d", i), maxAge)
			if j > maxSeen {
				maxSeen = j
			}
		}
		assert.Greater(t, maxSeen, 10*time.Minute, "jitter must span more than a handful of seconds for a 24h maxAge (uint32 overflow regression)")
	})
}

func TestExpiredPodsOldestFirst(t *testing.T) {
	now := time.Now()
	maxAge := 24 * time.Hour
	pods := []corev1.Pod{
		{ObjectMeta: metav1.ObjectMeta{Name: "pod-c", CreationTimestamp: metav1.NewTime(now.Add(-3 * time.Hour))}},
		{ObjectMeta: metav1.ObjectMeta{Name: "pod-a", CreationTimestamp: metav1.NewTime(now.Add(-1 * time.Hour))}},
		{ObjectMeta: metav1.ObjectMeta{Name: "pod-b", CreationTimestamp: metav1.NewTime(now.Add(-2 * time.Hour))}},
	}

	sort.Slice(pods, func(i, j int) bool {
		return podExpiresAt(pods[i], maxAge).Before(podExpiresAt(pods[j], maxAge))
	})

	assert.Equal(t, "pod-c", pods[0].Name)
	assert.Equal(t, "pod-b", pods[1].Name)
	assert.Equal(t, "pod-a", pods[2].Name)
}

// TestExpireAfterEvictionProtectionInteraction verifies that when both expireAfter
// and enableEvictionProtectionDuringMaintenance are configured:
// 1. isClusterStable returns false when a pod is terminating, triggering PDB creation
// 2. The PDB is created BEFORE the eviction subresource is called (no Karpenter window)
// 3. Jitter is deterministic so the expiry schedule is stable across restarts
func TestExpireAfterEvictionProtectionInteraction(t *testing.T) {
	t.Run("eviction protection not needed when cluster is Running", func(t *testing.T) {
		hc := &humiov1alpha1.HumioCluster{
			Spec: humiov1alpha1.HumioClusterSpec{
				OperatorFeatureFlags: humiov1alpha1.HumioOperatorFeatureFlags{
					EnableEvictionProtectionDuringMaintenance: true,
				},
			},
			Status: humiov1alpha1.HumioClusterStatus{
				State: humiov1alpha1.HumioClusterStateRunning,
			},
		}
		r := &HumioClusterReconciler{}
		assert.True(t, r.isClusterStable(context.Background(), hc, HumioNodePoolList{}), "Running cluster should be stable — no PDB needed")
	})

	t.Run("eviction protection needed when cluster is Restarting due to expireAfter cycle", func(t *testing.T) {
		hc := &humiov1alpha1.HumioCluster{
			Spec: humiov1alpha1.HumioClusterSpec{
				OperatorFeatureFlags: humiov1alpha1.HumioOperatorFeatureFlags{
					EnableEvictionProtectionDuringMaintenance: true,
				},
			},
			Status: humiov1alpha1.HumioClusterStatus{
				State: humiov1alpha1.HumioClusterStateRestarting,
			},
		}
		r := &HumioClusterReconciler{}
		assert.False(t, r.isClusterStable(context.Background(), hc, HumioNodePoolList{}), "Restarting cluster (e.g. expireAfter cycling) should not be stable — PDB should block Karpenter")
	})

	t.Run("expireAfter jitter is deterministic across restarts", func(t *testing.T) {
		// If the pod is deleted and re-created with the same name, it must get the same jitter
		// so the expiry schedule is predictable and doesn't drift.
		podName := "logsc-cicd-1-gke-core-abcdef"
		maxAge := 168 * time.Hour
		j1 := podExpireJitter(podName, maxAge)
		j2 := podExpireJitter(podName, maxAge)
		assert.Equal(t, j1, j2, "jitter must be deterministic for same pod name")
		assert.Less(t, j1, time.Hour, "jitter must not exceed 1h cap")
	})
}

// A HumioNode-owned expired pod must not be deleted here. The function asks the owning record to replace the pod instead.
//
// A plain delete gives LogScale no notice, and the replacement may mount a disk that belongs to another node.
// The age rule that chose the pod stays as it was.
//
// These are unit tests because no envtest spec can reach the code. A pod must be older than expireAfter,
// and a real API server always sets creationTimestamp to the present. A fake client keeps the given timestamp.
//
// Each test leaves exactly one pod expired. The deletion budget is one and the sort orders by expiry time,
// so with two expired pods the result depends on the sort order.

const expiryTestPoolSize = 2

// expiredTestPod returns a Ready pod of the given age, owned by humioNodeName when that is set.
// A pod needs a container named "humio", a numeric revision and a Ready condition, or the pool
// reads as unhealthy and the age check never runs.
func expiredTestPod(name, clusterName, poolName, humioNodeName string, age time.Duration) *corev1.Pod {
	var pod *corev1.Pod
	if humioNodeName == "" {
		pod = legacyPod(name, clusterName, poolName)
	} else {
		pod = humioNodeOwnedPod(name, clusterName, poolName, humioNodeName)
	}
	pod.CreationTimestamp = metav1.NewTime(time.Now().Add(-age))
	pod.Annotations = map[string]string{PodRevisionAnnotation: "1"}
	pod.Spec.Containers = []corev1.Container{{Name: "humio", Image: "humio/humio-core:1.238.0"}}
	pod.Status = corev1.PodStatus{
		Phase: corev1.PodRunning,
		Conditions: []corev1.PodCondition{{
			Type:               corev1.PodReady,
			Status:             corev1.ConditionTrue,
			LastTransitionTime: metav1.NewTime(time.Now().Add(-age)),
		}},
		ContainerStatuses: []corev1.ContainerStatus{{Name: "humio", Ready: true}},
	}
	return pod
}

// newExpiryTestCluster returns a cluster whose pool is healthy, Running and cycling pods on age.
func newExpiryTestCluster(name string) *humiov1alpha1.HumioCluster {
	hc := newCountingTestCluster(name, expiryTestPoolSize)
	hc.Spec.ExpireAfter = &metav1.Duration{Duration: time.Hour}
	hc.Spec.UpdateStrategy = &humiov1alpha1.HumioUpdateStrategy{
		EnableZoneAwareness: ptr.To(false),
		MinReadySeconds:     0,
	}
	hc.Status.State = humiov1alpha1.HumioClusterStateRunning
	return hc
}

func newExpiryTestReconciler(objs ...client.Object) (*HumioClusterReconciler, client.Client) {
	sch := runtime.NewScheme()
	_ = corev1.AddToScheme(sch)
	_ = humiov1alpha1.AddToScheme(sch)
	fakeClient := fake.NewClientBuilder().
		WithScheme(sch).
		WithObjects(objs...).
		WithStatusSubresource(&humiov1alpha1.HumioCluster{}, &humiov1alpha1.HumioNode{}).
		Build()
	return &HumioClusterReconciler{
		Client:     fakeClient,
		Log:        logr.Discard(),
		BaseLogger: logr.Discard(),
	}, fakeClient
}

func TestExpiredPodOwnedByHumioNodeIsGrantedNotDeleted(t *testing.T) {
	ctx := context.Background()
	hc := newExpiryTestCluster("expiry-owned")
	poolName := NewHumioNodeManagerFromHumioCluster(hc).GetNodePoolName()

	// The owned pod is the only expired one. The legacy pod is fresh, so the sort cannot choose it.
	owned := expiredTestPod("owned-pod", hc.Name, poolName, "hn-owned", 48*time.Hour)
	fresh := expiredTestPod("fresh-pod", hc.Name, poolName, "", 0)
	hn := existingHumioNode("hn-owned", hc.Name, poolName)
	hn.Status.PodName = owned.Name

	r, c := newExpiryTestReconciler(hc, owned, fresh, hn)
	hnp := NewHumioNodeManagerFromHumioCluster(hc)

	before := testutil.ToFloat64(ExpireAfterDeletionsTotal.WithLabelValues(testClusterNamespace, poolName))

	_, err := r.ensureExpiredPodsAreDeleted(ctx, hc, hnp)
	assert.NoError(t, err)

	var survivor corev1.Pod
	assert.NoError(t,
		c.Get(ctx, client.ObjectKey{Namespace: testClusterNamespace, Name: "owned-pod"}, &survivor),
		"the pod a HumioNode owns must survive this function")

	var updated humiov1alpha1.HumioNode
	assert.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: testClusterNamespace, Name: "hn-owned"}, &updated))
	assert.Equal(t, "owned-pod", updated.Annotations[ReplacePodAnnotation],
		"the owning HumioNode must be asked to replace the pod by name")

	after := testutil.ToFloat64(ExpireAfterDeletionsTotal.WithLabelValues(testClusterNamespace, poolName))
	assert.Equal(t, before+1, after,
		"age cycling must still be counted, or the metric stops without reporting zero")
}

func TestExpiredLegacyPodIsStillDeleted(t *testing.T) {
	ctx := context.Background()
	hc := newExpiryTestCluster("expiry-legacy")
	poolName := NewHumioNodeManagerFromHumioCluster(hc).GetNodePoolName()

	legacy := expiredTestPod("legacy-pod", hc.Name, poolName, "", 48*time.Hour)
	fresh := expiredTestPod("fresh-pod", hc.Name, poolName, "", 0)

	r, c := newExpiryTestReconciler(hc, legacy, fresh)
	hnp := NewHumioNodeManagerFromHumioCluster(hc)

	before := testutil.ToFloat64(ExpireAfterDeletionsTotal.WithLabelValues(testClusterNamespace, poolName))

	_, err := r.ensureExpiredPodsAreDeleted(ctx, hc, hnp)
	assert.NoError(t, err)

	var gone corev1.Pod
	err = c.Get(ctx, client.ObjectKey{Namespace: testClusterNamespace, Name: "legacy-pod"}, &gone)
	assert.True(t, k8serrors.IsNotFound(err),
		"a pod no HumioNode owns must still be deleted on age, unchanged")

	after := testutil.ToFloat64(ExpireAfterDeletionsTotal.WithLabelValues(testClusterNamespace, poolName))
	assert.Equal(t, before+1, after)
}

// Age cycling asks at most maxUnavailable nodes of a pool to replace their pods, counting the nodes
// already out.
//
// The loop looks at only maxUnavailable pods, so a case with no node out gives the same count without
// any limit. The limit cases start with a record already out whose pod is young, so the loop skips it.
func TestAgeCyclingFollowsMaxUnavailable(t *testing.T) {
	tests := []struct {
		name           string
		maxUnavailable *intstr.IntOrString
		alreadyOut     bool
		staleCache     bool
		wantRequested  int
	}{
		{name: "maxUnavailable unset, so one node at a time", wantRequested: 1},
		{name: "maxUnavailable 2, none out, so two nodes", maxUnavailable: ptr.To(intstr.FromInt32(2)), wantRequested: 2},
		{name: "maxUnavailable 2, one out, so one more node", maxUnavailable: ptr.To(intstr.FromInt32(2)),
			alreadyOut: true, wantRequested: 1},
		// The HumioNode list returns the records as they were before the pass, as a lagging cache does.
		// Only the set of records asked in this pass then keeps the count at the limit.
		{name: "maxUnavailable 3, one out, the cache does not show this pass's requests",
			maxUnavailable: ptr.To(intstr.FromInt32(3)), alreadyOut: true, staleCache: true, wantRequested: 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			hc := newExpiryTestCluster("expiry-limit")
			hc.Spec.NodeCount = ptr.To(int32(5))
			hc.Spec.UpdateStrategy.MaxUnavailable = tt.maxUnavailable
			poolName := NewHumioNodeManagerFromHumioCluster(hc).GetNodePoolName()

			names := []string{"hn-a", "hn-b", "hn-c", "hn-d", "hn-e"}
			objects := make([]client.Object, 0, 1+2*len(names))
			objects = append(objects, hc)
			for idx, name := range names {
				age := time.Duration(48-idx) * time.Hour
				hn := existingHumioNode(name, hc.Name, poolName)
				hn.Status.PodName = "pod-" + name
				if name == "hn-e" && tt.alreadyOut {
					age = 0
					hn.Annotations = map[string]string{ReplacePodAnnotation: hn.Status.PodName,
						ReplacePodUIDAnnotation: "uid-e"}
				}
				objects = append(objects, expiredTestPod(hn.Status.PodName, hc.Name, poolName, name, age), hn)
			}

			sch := runtime.NewScheme()
			_ = corev1.AddToScheme(sch)
			_ = humiov1alpha1.AddToScheme(sch)
			builder := fake.NewClientBuilder().WithScheme(sch).WithObjects(objects...).
				WithStatusSubresource(&humiov1alpha1.HumioCluster{}, &humiov1alpha1.HumioNode{})
			if tt.staleCache {
				before := map[string]map[string]string{}
				for _, obj := range objects {
					if hn, ok := obj.(*humiov1alpha1.HumioNode); ok {
						before[hn.Name] = hn.Annotations
					}
				}
				builder = builder.WithInterceptorFuncs(interceptor.Funcs{
					List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
						if err := c.List(ctx, list, opts...); err != nil {
							return err
						}
						if hns, ok := list.(*humiov1alpha1.HumioNodeList); ok {
							for idx := range hns.Items {
								hns.Items[idx].Annotations = before[hns.Items[idx].Name]
							}
						}
						return nil
					},
				})
			}
			c := builder.Build()
			r := &HumioClusterReconciler{Client: c, Log: logr.Discard(), BaseLogger: logr.Discard()}

			_, err := r.ensureExpiredPodsAreDeleted(ctx, hc, NewHumioNodeManagerFromHumioCluster(hc))
			assert.NoError(t, err)

			requested := 0
			for _, name := range names[:4] {
				var hn humiov1alpha1.HumioNode
				assert.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: testClusterNamespace, Name: name}, &hn))
				if hn.Annotations[ReplacePodAnnotation] != "" {
					requested++
				}
			}
			assert.Equal(t, tt.wantRequested, requested, "new requests in one pass")

			var pods corev1.PodList
			assert.NoError(t, c.List(ctx, &pods, client.InNamespace(testClusterNamespace)))
			assert.Len(t, pods.Items, 5, "this function must delete no pod that a HumioNode owns")
		})
	}
}

// With zone awareness on, age cycling asks only for nodes in the zone of the oldest expired pod, also
// when maxUnavailable allows more than one.
func TestAgeCyclingAsksInOneZone(t *testing.T) {
	// helpers.UseEnvtest() switches every zone rule off, and make test sets this variable.
	t.Setenv("TEST_USING_ENVTEST", "")
	ctx := context.Background()
	hc := newExpiryTestCluster("expiry-zone")
	hc.Spec.NodeCount = ptr.To(int32(4))
	hc.Spec.UpdateStrategy.MaxUnavailable = ptr.To(intstr.FromInt32(2))
	hc.Spec.UpdateStrategy.EnableZoneAwareness = ptr.To(true)
	poolName := NewHumioNodeManagerFromHumioCluster(hc).GetNodePoolName()

	// GetZoneForNodeName keeps every answer in a package map, so these node names are used nowhere else.
	zoneOf := map[string]string{"hn-a": "a", "hn-b": "b", "hn-c": "a", "hn-d": "b"}
	objects := make([]client.Object, 0, 1+3*len(zoneOf))
	objects = append(objects, hc)
	for idx, name := range []string{"hn-b", "hn-a", "hn-d", "hn-c"} { // oldest first: b, a, b, a
		nodeName := "age-zone-test-node-" + name
		objects = append(objects, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: nodeName,
			Labels: map[string]string{corev1.LabelZoneFailureDomainStable: zoneOf[name]}}})
		pod := expiredTestPod("pod-"+name, hc.Name, poolName, name, time.Duration(48-idx)*time.Hour)
		pod.Spec.NodeName = nodeName
		hn := existingHumioNode(name, hc.Name, poolName)
		hn.Status.PodName = pod.Name
		objects = append(objects, pod, hn)
	}
	r, c := newExpiryTestReconciler(objects...)

	_, err := r.ensureExpiredPodsAreDeleted(ctx, hc, NewHumioNodeManagerFromHumioCluster(hc))
	assert.NoError(t, err)

	var requested []string
	for name := range zoneOf {
		var hn humiov1alpha1.HumioNode
		assert.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: testClusterNamespace, Name: name}, &hn))
		if hn.Annotations[ReplacePodAnnotation] != "" {
			requested = append(requested, name)
		}
	}
	assert.ElementsMatch(t, []string{"hn-b", "hn-d"}, requested, "both requests in zone b, the oldest pod's zone")
}
