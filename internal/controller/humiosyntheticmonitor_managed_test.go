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
	"strings"
	"testing"
	"time"

	humiov1alpha1 "github.com/humio/humio-operator/api/v1alpha1"
	humioapi "github.com/humio/humio-operator/internal/api"
	"github.com/humio/humio-operator/internal/humio"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// hsmManagedMonitor returns the monitor "edge" of the external test cluster, with
// managedRepository set and no probe enabled.
func hsmManagedMonitor() *humiov1alpha1.HumioSyntheticMonitor {
	return &humiov1alpha1.HumioSyntheticMonitor{
		ObjectMeta: metav1.ObjectMeta{Name: "edge", Namespace: hsmTestNamespace},
		Spec:       humiov1alpha1.HumioSyntheticMonitorSpec{ExternalClusterName: hsmTestClusterName, ManagedRepository: true},
	}
}

func TestHumioSyntheticMonitor_ManagedNames(t *testing.T) {
	hsm := hsmManagedMonitor()
	assert.Equal(t, "edge-synthetic", managedObjectName(hsm))
	assert.Equal(t, "edge-synthetic-ingest-token", managedTokenSecretName(hsm))
}

func TestHumioSyntheticMonitor_ManagedRepositoryDefault(t *testing.T) {
	hsm := hsmManagedMonitor()
	assert.Equal(t, "edge-synthetic", repositoryOrDefault("", hsm), "managed: the derived repository")
	assert.Equal(t, "probe-repo", repositoryOrDefault("probe-repo", hsm), "a probe's own repositoryName wins")
	hsm.Spec.RepositoryName = "mine"
	assert.Equal(t, "mine", repositoryOrDefault("", hsm), "spec.repositoryName wins over the managed one")
	hsm.Spec.RepositoryName, hsm.Spec.ManagedRepository = "", false
	assert.Equal(t, "", repositoryOrDefault("", hsm), "unmanaged: unchanged")
}

func TestHumioSyntheticMonitor_ManagedTokenRef(t *testing.T) {
	hsm := hsmManagedMonitor()
	assert.Equal(t, &humiov1alpha1.SyntheticMonitorSecretKeyRef{Name: "edge-synthetic-ingest-token", Key: "token"}, ingestTokenRef(nil, hsm))
	own := &humiov1alpha1.SyntheticMonitorSecretKeyRef{Name: "x", Key: "k"}
	assert.Same(t, own, ingestTokenRef(own, hsm), "an explicit ref wins")
	hsm.Spec.ManagedRepository = false
	assert.Nil(t, ingestTokenRef(nil, hsm))
}

// hsmManagedSpec is the probe and export configuration of a planner case. Each field is enabled
// when it is set; a ref or repository left empty is left to managedRepository.
type hsmManagedSpec struct {
	repo                        string // spec.repositoryName
	health, ingest, search, exp bool
	ingestRepo, exportRepo      string // per-probe repositoryName
	ingestRef, exportRef        bool   // whether the probe or export has its own token ref
}

func (s hsmManagedSpec) monitor(managed bool) *humiov1alpha1.HumioSyntheticMonitor {
	hsm := hsmManagedMonitor()
	hsm.Spec.ManagedRepository, hsm.Spec.RepositoryName = managed, s.repo
	ref := func(set bool) *humiov1alpha1.SyntheticMonitorSecretKeyRef {
		if !set {
			return nil
		}
		return &humiov1alpha1.SyntheticMonitorSecretKeyRef{Name: "own-token"}
	}
	if s.health {
		hsm.Spec.HealthProbe = &humiov1alpha1.HealthProbeSpec{Enabled: true}
	}
	if s.ingest {
		hsm.Spec.IngestProbe = &humiov1alpha1.IngestProbeSpec{Enabled: true, RepositoryName: s.ingestRepo, IngestTokenSecretRef: ref(s.ingestRef)}
	}
	if s.search {
		hsm.Spec.SearchProbe = &humiov1alpha1.SearchProbeSpec{Enabled: true}
	}
	if s.exp {
		hsm.Spec.LogScaleExport = &humiov1alpha1.LogScaleExportSpec{Enabled: true, RepositoryName: s.exportRepo, IngestTokenSecretRef: ref(s.exportRef)}
	}
	return hsm
}

// TestHumioSyntheticMonitor_PlanManagedObjects verifies which objects a monitor with
// managedRepository needs: the repository only when some enabled probe or export lands in the
// managed repository, the token only when an enabled ingest probe or export has no token ref of
// its own, for the one repository that token can write to.
func TestHumioSyntheticMonitor_PlanManagedObjects(t *testing.T) {
	tests := []struct {
		name    string
		spec    hsmManagedSpec
		managed bool
		want    managedPlan
		wantErr string
	}{
		{name: "not managed", spec: hsmManagedSpec{ingest: true, ingestRef: true, repo: "r"}, managed: false, want: managedPlan{}},
		{name: "health only needs nothing", spec: hsmManagedSpec{health: true}, managed: true, want: managedPlan{}},
		{name: "ingest needs both", spec: hsmManagedSpec{ingest: true}, managed: true,
			want: managedPlan{repository: true, token: true, tokenRepository: "edge-synthetic"}},
		{name: "search needs the repository only", spec: hsmManagedSpec{search: true}, managed: true,
			want: managedPlan{repository: true}},
		{name: "export needs both", spec: hsmManagedSpec{exp: true}, managed: true,
			want: managedPlan{repository: true, token: true, tokenRepository: "edge-synthetic"}},
		{name: "a user repository gets a managed token, no managed repository", spec: hsmManagedSpec{repo: "mine", ingest: true}, managed: true,
			want: managedPlan{token: true, tokenRepository: "mine"}},
		{name: "everything explicit needs nothing", spec: hsmManagedSpec{repo: "mine", ingest: true, ingestRef: true, exp: true, exportRef: true}, managed: true,
			want: managedPlan{}},
		{name: "a probe repository keeps its own; search still lands in the managed one", spec: hsmManagedSpec{ingest: true, ingestRepo: "probe-repo", ingestRef: true, search: true}, managed: true,
			want: managedPlan{repository: true}},
		{name: "ingest and export sharing the managed token across repositories is an error",
			spec: hsmManagedSpec{ingest: true, exp: true, exportRepo: "other"}, managed: true,
			wantErr: "export uses the managed ingest token, which only writes to edge-synthetic"},
		{name: "export alone on another repository gets the token for that repository",
			spec: hsmManagedSpec{ingest: true, ingestRef: true, ingestRepo: "probe-repo", exp: true, exportRepo: "other"}, managed: true,
			want: managedPlan{token: true, tokenRepository: "other"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := planManagedObjects(tt.spec.monitor(tt.managed))
			if tt.wantErr != "" {
				assert.ErrorContains(t, err, tt.wantErr)
				return
			}
			assert.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

// TestHumioSyntheticMonitor_EnsureManagedObjects verifies that the managed repository and token
// are created once, with no owner, the monitor's labels and the probe's needs; that existing ones
// for the same cluster are left exactly as they are; and that one for another cluster or
// repository is a config error instead of being taken over.
func TestHumioSyntheticMonitor_EnsureManagedObjects(t *testing.T) {
	ingestMonitor := func() *humiov1alpha1.HumioSyntheticMonitor {
		hsm := hsmManagedSpec{ingest: true}.monitor(true)
		hsm.Labels = map[string]string{"app.kubernetes.io/managed-by": "logscale-ops-operator", "team": "obs"}
		return hsm
	}
	key := types.NamespacedName{Namespace: hsmTestNamespace, Name: "edge-synthetic"}

	t.Run("creates the repository and the token", func(t *testing.T) {
		hsm := ingestMonitor()
		r := hsmTestReconciler(t, fake.NewClientBuilder().WithScheme(hsmTestScheme(t)).Build())

		ready, err := r.ensureManagedObjects(context.Background(), hsm)
		require.NoError(t, err)
		assert.False(t, ready, "a repository created just now is not in LogScale yet")

		repo := &humiov1alpha1.HumioRepository{}
		require.NoError(t, r.Get(context.Background(), key, repo))
		assert.Equal(t, "edge-synthetic", repo.Spec.Name)
		assert.Equal(t, hsmTestClusterName, repo.Spec.ExternalClusterName)
		assert.Empty(t, repo.Spec.ManagedClusterName)
		require.NotNil(t, repo.Spec.Retention.TimeInDays)
		assert.Equal(t, int32(30), *repo.Spec.Retention.TimeInDays)
		assert.False(t, repo.Spec.AllowDataDeletion, "the operator must never be able to delete the probe data")
		assert.Empty(t, repo.OwnerReferences, "deleting the monitor keeps the repository")
		assert.Equal(t, hsm.Labels, repo.Labels, "the labels let the cache see it in WATCH_LABEL_SELECTOR mode")
		assert.Equal(t, "edge", repo.Annotations[managedByMonitorAnnotation])

		token := &humiov1alpha1.HumioIngestToken{}
		require.NoError(t, r.Get(context.Background(), key, token))
		assert.Equal(t, "edge-synthetic", token.Spec.Name)
		assert.Equal(t, "edge-synthetic", token.Spec.RepositoryName)
		assert.Equal(t, "edge-synthetic-ingest-token", token.Spec.TokenSecretName)
		assert.Nil(t, token.Spec.ParserName, "structured ingest runs the token's parser, so it must have none")
		assert.Equal(t, hsmTestClusterName, token.Spec.ExternalClusterName)
		assert.Empty(t, token.OwnerReferences, "deleting the monitor keeps the token")
		assert.Equal(t, hsm.Labels, token.Labels)
	})

	t.Run("reuses existing objects for the same cluster unchanged", func(t *testing.T) {
		days := int32(7)
		repo := &humiov1alpha1.HumioRepository{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
			Spec: humiov1alpha1.HumioRepositorySpec{ExternalClusterName: hsmTestClusterName, Name: "edge-synthetic",
				Retention: humiov1alpha1.HumioRetention{TimeInDays: &days}},
		}
		token := &humiov1alpha1.HumioIngestToken{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
			Spec: humiov1alpha1.HumioIngestTokenSpec{ExternalClusterName: hsmTestClusterName, Name: "edge-synthetic",
				RepositoryName: "edge-synthetic", TokenSecretName: "edge-synthetic-ingest-token"},
		}
		r := hsmTestReconciler(t, fake.NewClientBuilder().WithScheme(hsmTestScheme(t)).WithObjects(repo, token).Build())

		ready, err := r.ensureManagedObjects(context.Background(), ingestMonitor())
		require.NoError(t, err)
		assert.False(t, ready, "a reused repository counts once its controller reports it Exists")

		stored := &humiov1alpha1.HumioRepository{}
		require.NoError(t, r.Get(context.Background(), key, stored))
		assert.Equal(t, int32(7), *stored.Spec.Retention.TimeInDays, "a user's edit of the managed repository is kept")
		assert.Empty(t, stored.Labels, "an existing object is not relabelled")
	})

	t.Run("a repository of another cluster is a config error", func(t *testing.T) {
		repo := &humiov1alpha1.HumioRepository{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
			Spec:       humiov1alpha1.HumioRepositorySpec{ManagedClusterName: "another-cluster", Name: "edge-synthetic"},
		}
		r := hsmTestReconciler(t, fake.NewClientBuilder().WithScheme(hsmTestScheme(t)).WithObjects(repo).Build())

		_, err := r.ensureManagedObjects(context.Background(), ingestMonitor())
		assert.ErrorContains(t, err, "HumioRepository edge-synthetic exists for another cluster")
	})

	t.Run("a token of another repository is a config error", func(t *testing.T) {
		token := &humiov1alpha1.HumioIngestToken{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
			Spec: humiov1alpha1.HumioIngestTokenSpec{ExternalClusterName: hsmTestClusterName, Name: "edge-synthetic",
				RepositoryName: "somewhere-else"},
		}
		r := hsmTestReconciler(t, fake.NewClientBuilder().WithScheme(hsmTestScheme(t)).WithObjects(token).Build())

		_, err := r.ensureManagedObjects(context.Background(), ingestMonitor())
		assert.ErrorContains(t, err, "HumioIngestToken edge-synthetic writes to repository somewhere-else, not edge-synthetic")
	})

	t.Run("an unmanaged monitor creates nothing", func(t *testing.T) {
		hsm := ingestMonitor()
		hsm.Spec.ManagedRepository = false
		k8sClient := fake.NewClientBuilder().WithScheme(hsmTestScheme(t)).Build()
		r := hsmTestReconciler(t, k8sClient)

		ready, err := r.ensureManagedObjects(context.Background(), hsm)
		require.NoError(t, err)
		assert.True(t, ready, "a monitor without managedRepository waits for nothing")
		repos := &humiov1alpha1.HumioRepositoryList{}
		require.NoError(t, k8sClient.List(context.Background(), repos))
		assert.Empty(t, repos.Items)
	})
}

// TestHumioSyntheticMonitorReconcile_ManagedRepository verifies the whole flow of a monitor that
// names no repository or token: the first reconcile creates the managed objects and reports
// that it waits for the token Secret, without posting or counting a cycle; once the
// HumioIngestToken controller has written the Secret, the ingest probe and export post to the
// managed repository with the managed token.
func TestHumioSyntheticMonitorReconcile_ManagedRepository(t *testing.T) {
	mock := newTestSyntheticMock()
	// A healthy cluster, so Ready reports the wait rather than the defaulted health probe failing.
	mock.healthResp = &humio.HealthResponse{Status: humio.HealthStatusOK}
	mock.searchEvent = hsmFoundEvent(20 * time.Millisecond)
	hsm := hsmManagedSpec{ingest: true, exp: true}.monitor(true)
	hsm.Name, hsm.Generation = "managed-flow", 1
	hsm.Spec.IngestProbe.IntervalSeconds, hsm.Spec.IngestProbe.TimeoutSeconds = 60, 10
	hsm.Spec.IngestProbe.VerifyDelaySeconds, hsm.Spec.IngestProbe.MaxVerifyRetries = 5, 6
	r := hsmReconcileFixture(t, mock, hsm)

	_, stored := hsmReconcile(t, r, hsm)

	key := types.NamespacedName{Namespace: hsmTestNamespace, Name: "managed-flow-synthetic"}
	repo := &humiov1alpha1.HumioRepository{}
	require.NoError(t, r.Get(context.Background(), key, repo), "the managed repository is created")
	require.NoError(t, r.Get(context.Background(), key, &humiov1alpha1.HumioIngestToken{}), "the managed token is created")
	assert.Equal(t, "waiting for the managed repository managed-flow-synthetic", hsmReadyCondition(t, stored).Message)

	// The HumioRepository controller marks it Exists once LogScale has created it; the token's
	// Secret is not written yet.
	repo.Status.State = humiov1alpha1.HumioRepositoryStateExists
	require.NoError(t, r.Status().Update(context.Background(), repo))
	_, stored = hsmReconcile(t, r, stored)
	ready := hsmReadyCondition(t, stored)
	assert.Equal(t, metav1.ConditionFalse, ready.Status)
	assert.Equal(t, humiov1alpha1.HumioSyntheticMonitorReasonConfigError, ready.Reason)
	assert.Equal(t, "waiting for the managed ingest token Secret managed-flow-synthetic-ingest-token", ready.Message)
	assert.Empty(t, mock.ingestCalls, "nothing is posted before the token exists")
	assert.True(t, stored.Status.IngestProbe == nil || stored.Status.IngestProbe.LastExecutedAt.IsZero(),
		"waiting for the managed token is not a cycle, so the first real cycle is not pushed back an interval")
	configErrors := getSyntheticCounterValue(t, "humio_synthetic_probe_errors_total", map[string]string{
		"namespace": hsmTestNamespace, "cluster": hsmTestClusterName, "cluster_state": "External",
		"monitor": "managed-flow", "probe_type": "ingest", "reason": "config_error",
	})
	assert.Zero(t, configErrors, "waiting for the managed token is not counted as a config error")

	// The HumioIngestToken controller writes the Secret once LogScale has created the token.
	require.NoError(t, r.Create(context.Background(), &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "managed-flow-synthetic-ingest-token", Namespace: hsmTestNamespace},
		Data:       map[string][]byte{"token": []byte("managed-ingest-token")},
	}))
	hsmReconcile(t, r, stored)

	require.NotEmpty(t, mock.ingestCalls, "the ingest probe posts once the token exists")
	assert.Equal(t, "managed-flow-synthetic", mock.ingestCalls[0].Repository, "the probe posts to the managed repository")
	tokens := make([]string, 0, len(mock.httpClientCalls))
	for _, call := range mock.httpClientCalls {
		tokens = append(tokens, call.Config.Token)
	}
	assert.Contains(t, tokens, "managed-ingest-token", "the probe client uses the managed token")
}

// TestHumioSyntheticMonitorReconcile_WaitsForManagedRepository verifies that while the managed
// repository does not exist in LogScale yet, the search probe does not run a query job: one
// run that early is rejected by LogScale and counted as config_error, and the next comes only an
// interval (15 min) later. The monitor waits instead, and searches once the repository exists.
func TestHumioSyntheticMonitorReconcile_WaitsForManagedRepository(t *testing.T) {
	mock := newTestSyntheticMock()
	// A healthy cluster, so Ready reports the wait rather than the defaulted health probe failing.
	mock.healthResp = &humio.HealthResponse{Status: humio.HealthStatusOK}
	hsm := hsmManagedSpec{search: true}.monitor(true)
	hsm.Name, hsm.Generation = "managed-search", 1
	hsm.Spec.SearchProbe.IntervalSeconds, hsm.Spec.SearchProbe.MaxDurationSeconds = 900, 60
	hsm.Spec.SearchProbe.PollDelaySeconds, hsm.Spec.SearchProbe.SearchWindow = 2, "1d"
	r := hsmReconcileFixture(t, mock, hsm)

	result, stored := hsmReconcile(t, r, hsm)

	assert.Zero(t, mock.createJobCalls, "no query job before the managed repository exists in LogScale")
	ready := hsmReadyCondition(t, stored)
	assert.Equal(t, metav1.ConditionFalse, ready.Status)
	assert.Equal(t, "waiting for the managed repository managed-search-synthetic", ready.Message)
	assert.True(t, stored.Status.SearchProbe == nil || stored.Status.SearchProbe.LastExecutedAt.IsZero(), "waiting is not a cycle")
	assert.LessOrEqual(t, result.RequeueAfter, managedTokenWait, "the wait is retried soon, not after the search interval")

	// The HumioRepository controller marks it Exists once LogScale has created it.
	repo := &humiov1alpha1.HumioRepository{}
	require.NoError(t, r.Get(context.Background(), types.NamespacedName{Namespace: hsmTestNamespace, Name: "managed-search-synthetic"}, repo))
	repo.Status.State = humiov1alpha1.HumioRepositoryStateExists
	require.NoError(t, r.Status().Update(context.Background(), repo))
	hsmReconcile(t, r, stored)

	assert.Equal(t, 1, mock.createJobCalls, "the search runs once the repository exists")
	assert.Equal(t, []string{"managed-search-synthetic"}, mock.queryJobRepos[:1])
}

// TestEmitLogScaleEvent_ManagedTokenNotWrittenYet verifies that an export in the seconds before
// the managed token's Secret exists is skipped without counting against the export circuit
// breaker: the Secret is late, not the export repository broken.
func TestEmitLogScaleEvent_ManagedTokenNotWrittenYet(t *testing.T) {
	mock := newTestSyntheticMock()
	hsm := hsmManagedSpec{exp: true}.monitor(true)
	r := hsmReconcileFixture(t, mock, hsm)

	r.emitLogScaleEvent(context.Background(), humioapi.NewClient(humioapi.Config{}), hsm, probeExport{probeType: probeTypeHealth, success: true}, "trace")

	assert.Empty(t, mock.ingestCalls, "nothing can be sent without the token")
	assert.True(t, hsm.Status.ExportStatus == nil || hsm.Status.ExportStatus.ConsecutiveFailures == 0,
		"a managed token Secret that is not written yet is not an export failure")
}

// TestHumioSyntheticMonitor_ManagedProbeDefaults verifies that a monitor with managedRepository and
// no probe sections runs the health, ingest and search probes with the CRD's defaults and exports
// their results, that an explicit section (enabled or not) is left exactly as written, and that
// unmanaged monitors are unchanged.
func TestHumioSyntheticMonitor_ManagedProbeDefaults(t *testing.T) {
	t.Run("a managed monitor with no probes gets health, ingest and search", func(t *testing.T) {
		hsm := hsmManagedMonitor()
		ApplyManagedProbeDefaults(hsm)

		require.NotNil(t, hsm.Spec.HealthProbe)
		assert.Equal(t, humiov1alpha1.HealthProbeSpec{Enabled: true, IntervalSeconds: 30, TimeoutSeconds: 10}, *hsm.Spec.HealthProbe)
		require.NotNil(t, hsm.Spec.IngestProbe)
		assert.Equal(t, humiov1alpha1.IngestProbeSpec{Enabled: true, IntervalSeconds: 60, TimeoutSeconds: 10, VerifyDelaySeconds: 5, MaxVerifyRetries: 6}, *hsm.Spec.IngestProbe)
		require.NotNil(t, hsm.Spec.SearchProbe)
		assert.Equal(t, humiov1alpha1.SearchProbeSpec{Enabled: true, IntervalSeconds: 900, SearchWindow: "1d", MaxDurationSeconds: 60, PollDelaySeconds: 2}, *hsm.Spec.SearchProbe)
		require.NotNil(t, hsm.Spec.LogScaleExport)
		assert.Equal(t, humiov1alpha1.LogScaleExportSpec{Enabled: true}, *hsm.Spec.LogScaleExport,
			"export is on, to the managed repository with the managed token")
	})

	t.Run("an explicit section is kept as written, including enabled: false", func(t *testing.T) {
		hsm := hsmManagedMonitor()
		hsm.Spec.LogScaleExport = &humiov1alpha1.LogScaleExportSpec{Enabled: false}
		hsm.Spec.SearchProbe = &humiov1alpha1.SearchProbeSpec{Enabled: false, IntervalSeconds: 600}
		hsm.Spec.IngestProbe = &humiov1alpha1.IngestProbeSpec{Enabled: true, IntervalSeconds: 120}
		ApplyManagedProbeDefaults(hsm)

		assert.Equal(t, humiov1alpha1.SearchProbeSpec{Enabled: false, IntervalSeconds: 600}, *hsm.Spec.SearchProbe, "turning a probe off still works")
		assert.False(t, hsm.Spec.LogScaleExport.Enabled, "turning export off still works")
		assert.Equal(t, humiov1alpha1.IngestProbeSpec{Enabled: true, IntervalSeconds: 120}, *hsm.Spec.IngestProbe, "the API server already defaulted a written section")
		require.NotNil(t, hsm.Spec.HealthProbe, "only the omitted section is filled in")
		assert.True(t, hsm.Spec.HealthProbe.Enabled)
	})

	t.Run("an unmanaged monitor is unchanged", func(t *testing.T) {
		hsm := hsmManagedMonitor()
		hsm.Spec.ManagedRepository = false
		ApplyManagedProbeDefaults(hsm)

		assert.Nil(t, hsm.Spec.HealthProbe)
		assert.Nil(t, hsm.Spec.IngestProbe)
		assert.Nil(t, hsm.Spec.SearchProbe)
		assert.Nil(t, hsm.Spec.LogScaleExport)
	})
}

// TestHumioSyntheticMonitorReconcile_TwoLineManagedSpec verifies that a monitor whose spec is only
// a cluster and managedRepository: true creates its repository and token and runs the health,
// ingest and search probes, and that the stored spec stays as the user wrote it.
func TestHumioSyntheticMonitorReconcile_TwoLineManagedSpec(t *testing.T) {
	mock := newTestSyntheticMock()
	mock.healthResp = &humio.HealthResponse{Status: humio.HealthStatusOK}
	mock.searchEvent = hsmFoundEvent(20 * time.Millisecond)
	hsm := hsmManagedMonitor()
	hsm.Name, hsm.Generation = "two-line", 1
	r := hsmReconcileFixture(t, mock, hsm)

	_, stored := hsmReconcile(t, r, hsm)

	key := types.NamespacedName{Namespace: hsmTestNamespace, Name: "two-line-synthetic"}
	repo := &humiov1alpha1.HumioRepository{}
	require.NoError(t, r.Get(context.Background(), key, repo), "the managed repository is created for the defaulted probes")
	require.NoError(t, r.Get(context.Background(), key, &humiov1alpha1.HumioIngestToken{}), "the managed token is created for the defaulted ingest probe")
	require.NotNil(t, stored.Status.HealthProbe, "the defaulted health probe runs at once; it needs no repository")
	assert.True(t, stored.Status.HealthProbe.LastSuccess)

	// LogScale gets the repository, then the token controller writes the Secret.
	repo.Status.State = humiov1alpha1.HumioRepositoryStateExists
	require.NoError(t, r.Status().Update(context.Background(), repo))
	require.NoError(t, r.Create(context.Background(), &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "two-line-synthetic-ingest-token", Namespace: hsmTestNamespace},
		Data:       map[string][]byte{"token": []byte("managed-ingest-token")},
	}))
	_, stored = hsmReconcile(t, r, stored)

	assert.NotEmpty(t, mock.ingestCalls, "the defaulted ingest probe posts")
	assert.Equal(t, 1, mock.createJobCalls, "the defaulted search probe runs")
	// Export events are JSON with a probe_type; the ingest probe's own event is its event ID.
	var exported []string
	for _, call := range mock.ingestCalls {
		if strings.Contains(call.EventID, `"probe_type"`) {
			assert.Equal(t, "two-line-synthetic", call.Repository, "export writes to the managed repository")
			exported = append(exported, call.EventID)
		}
	}
	assert.NotEmpty(t, exported, "the defaulted export sends the probes' results")
	assert.Nil(t, stored.Spec.HealthProbe, "the defaults are not written to the spec")
	assert.Nil(t, stored.Spec.IngestProbe)
	assert.Nil(t, stored.Spec.SearchProbe)
	assert.Nil(t, stored.Spec.LogScaleExport)
}

// TestHumioSyntheticMonitorReconcile_OutageAfterManagedRepositoryExisted verifies that once the
// managed repository has existed in LogScale, a later outage, during which the HumioRepository
// controller reports it NotFound because every GetRepository error looks like that, makes the
// probes run and fail instead of pausing them as "waiting for the managed repository". A paused
// monitor would record nothing during the outage it is there to detect.
func TestHumioSyntheticMonitorReconcile_OutageAfterManagedRepositoryExisted(t *testing.T) {
	mock := newTestSyntheticMock()
	mock.healthResp = &humio.HealthResponse{Status: humio.HealthStatusOK}
	hsm := hsmManagedSpec{search: true}.monitor(true)
	hsm.Name, hsm.Generation = "outage", 1
	hsm.Spec.SearchProbe.IntervalSeconds, hsm.Spec.SearchProbe.MaxDurationSeconds = 60, 30
	hsm.Spec.SearchProbe.PollDelaySeconds, hsm.Spec.SearchProbe.SearchWindow = 2, "1d"
	hsm.Spec.LogScaleExport = &humiov1alpha1.LogScaleExportSpec{Enabled: false}
	hsm.Spec.IngestProbe = &humiov1alpha1.IngestProbeSpec{Enabled: false}
	r := hsmReconcileFixture(t, mock, hsm)
	key := types.NamespacedName{Namespace: hsmTestNamespace, Name: "outage-synthetic"}

	// First reconcile creates the repository; its controller then reports it Exists.
	_, stored := hsmReconcile(t, r, hsm)
	repo := &humiov1alpha1.HumioRepository{}
	require.NoError(t, r.Get(context.Background(), key, repo))
	repo.Status.State = humiov1alpha1.HumioRepositoryStateExists
	require.NoError(t, r.Status().Update(context.Background(), repo))
	_, stored = hsmReconcile(t, r, stored)
	assert.Equal(t, "outage-synthetic", stored.Status.ManagedRepositoryCreated, "the monitor remembers the repository existed")
	searchesBefore := mock.createJobCalls

	// LogScale goes down: the repository controller now reports the repository NotFound, and
	// the search fails.
	require.NoError(t, r.Get(context.Background(), key, repo))
	repo.Status.State = humiov1alpha1.HumioRepositoryStateNotFound
	require.NoError(t, r.Status().Update(context.Background(), repo))
	mock.createJobErr = errors.New("connection refused")
	stored.Status.SearchProbe.LastExecutedAt = metav1.NewTime(time.Now().Add(-2 * time.Minute)) // the next search is due
	require.NoError(t, r.Status().Update(context.Background(), stored))
	_, stored = hsmReconcile(t, r, stored)

	assert.Equal(t, searchesBefore+1, mock.createJobCalls, "the search still runs during the outage")
	assert.Equal(t, probeFailureCreateError, stored.Status.SearchProbe.LastFailureReason, "and the outage is counted as a failure")
	assert.NotEqual(t, "waiting for the managed repository outage-synthetic", hsmReadyCondition(t, stored).Message)
}

// TestHumioSyntheticMonitor_ManagedIngestDefaultKeepsCrossProbeRule verifies that the ingest probe
// filled in for a managed monitor keeps the admission rule 2 × ingest interval > search
// maxDurationSeconds + 10 when the user wrote only a search section with a long limit. The rule
// can't check a section that wasn't written, so the filled-in interval must satisfy it itself.
func TestHumioSyntheticMonitor_ManagedIngestDefaultKeepsCrossProbeRule(t *testing.T) {
	for _, maxDuration := range []int{60, 120, 300} {
		hsm := hsmManagedMonitor()
		hsm.Spec.SearchProbe = &humiov1alpha1.SearchProbeSpec{Enabled: true, IntervalSeconds: 900, MaxDurationSeconds: maxDuration}
		ApplyManagedProbeDefaults(hsm)
		interval := hsm.Spec.IngestProbe.IntervalSeconds
		assert.Greater(t, 2*interval, maxDuration+10, "maxDurationSeconds %d: ingest interval %d breaks the cross-probe rule", maxDuration, interval)
		assert.GreaterOrEqual(t, interval, 60, "never below the normal default")
	}
}

// TestEmitLogScaleEvent_WaitsForManagedRepository verifies that an export that writes to the
// managed repository with its own token waits, without counting against the circuit breaker,
// until LogScale has the repository.
func TestEmitLogScaleEvent_WaitsForManagedRepository(t *testing.T) {
	mock := newTestSyntheticMock()
	mock.exportIngestErr = errors.New("ingest returned HTTP 404")
	hsm := hsmManagedSpec{exp: true, exportRef: true}.monitor(true)
	r := hsmReconcileFixture(t, mock, hsm, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "own-token", Namespace: hsmTestNamespace},
		Data:       map[string][]byte{"token": []byte("export-token")},
	})

	r.emitLogScaleEvent(context.Background(), humioapi.NewClient(humioapi.Config{}), hsm, probeExport{probeType: probeTypeHealth, success: true}, "trace")

	assert.Empty(t, mock.ingestCalls, "nothing is sent to a repository LogScale doesn't have yet")
	assert.True(t, hsm.Status.ExportStatus == nil || hsm.Status.ExportStatus.ConsecutiveFailures == 0,
		"a managed repository still being created is not an export failure")
}

// TestHumioSyntheticMonitorReconcile_WaitDoesNotHideFailingProbe verifies that the "waiting for
// the managed repository" condition does not replace a failing health probe on Ready.
func TestHumioSyntheticMonitorReconcile_WaitDoesNotHideFailingProbe(t *testing.T) {
	mock := newTestSyntheticMock()
	mock.healthErr = errors.New("connection refused")
	hsm := hsmManagedSpec{health: true, search: true}.monitor(true)
	hsm.Name, hsm.Generation = "hidden", 1
	hsm.Spec.HealthProbe.IntervalSeconds, hsm.Spec.HealthProbe.TimeoutSeconds = 30, 10
	hsm.Spec.SearchProbe.IntervalSeconds, hsm.Spec.SearchProbe.MaxDurationSeconds = 900, 60
	hsm.Spec.SearchProbe.PollDelaySeconds, hsm.Spec.SearchProbe.SearchWindow = 2, "1d"
	r := hsmReconcileFixture(t, mock, hsm)

	_, stored := hsmReconcile(t, r, hsm)

	ready := hsmReadyCondition(t, stored)
	assert.Equal(t, humiov1alpha1.HumioSyntheticMonitorReasonProbesFailing, ready.Reason, "a failing probe wins over a wait")
	assert.Contains(t, ready.Message, "health")
}

// TestHumioSyntheticMonitor_EnsureManagedObjectsRejectsLookalikes verifies that an existing object
// with the managed name is not taken as the managed one when it manages a different LogScale
// repository, or writes its token to a different Secret, since the probes would then wait for a
// repository or Secret that nobody creates.
func TestHumioSyntheticMonitor_EnsureManagedObjectsRejectsLookalikes(t *testing.T) {
	key := types.NamespacedName{Namespace: hsmTestNamespace, Name: "edge-synthetic"}
	ingestMonitor := hsmManagedSpec{ingest: true}.monitor(true)

	t.Run("a repository CR for another LogScale repository", func(t *testing.T) {
		repo := &humiov1alpha1.HumioRepository{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
			Spec:       humiov1alpha1.HumioRepositorySpec{ExternalClusterName: hsmTestClusterName, Name: "other-repo"},
		}
		r := hsmTestReconciler(t, fake.NewClientBuilder().WithScheme(hsmTestScheme(t)).WithObjects(repo).Build())
		_, err := r.ensureManagedObjects(context.Background(), ingestMonitor)
		assert.ErrorContains(t, err, "HumioRepository edge-synthetic manages repository other-repo, not edge-synthetic")
	})

	t.Run("a token CR that writes another Secret", func(t *testing.T) {
		token := &humiov1alpha1.HumioIngestToken{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
			Spec: humiov1alpha1.HumioIngestTokenSpec{ExternalClusterName: hsmTestClusterName, Name: "edge-synthetic",
				RepositoryName: "edge-synthetic", TokenSecretName: "somebody-elses-secret"},
		}
		r := hsmTestReconciler(t, fake.NewClientBuilder().WithScheme(hsmTestScheme(t)).WithObjects(token).Build())
		_, err := r.ensureManagedObjects(context.Background(), ingestMonitor)
		assert.ErrorContains(t, err, `HumioIngestToken edge-synthetic writes its token to Secret "somebody-elses-secret", not edge-synthetic-ingest-token`)
	})
}
