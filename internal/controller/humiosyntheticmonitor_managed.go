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
	"maps"
	"strings"
	"time"

	humiov1alpha1 "github.com/humio/humio-operator/api/v1alpha1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// managedObjectName is the name of the HumioRepository and the HumioIngestToken, and of the
// repository and the ingest token in LogScale, that the operator manages for hsm.
func managedObjectName(hsm *humiov1alpha1.HumioSyntheticMonitor) string {
	return hsm.Name + "-synthetic"
}

// managedTokenSecretName is the Secret the managed HumioIngestToken of hsm writes its token to.
func managedTokenSecretName(hsm *humiov1alpha1.HumioSyntheticMonitor) string {
	return managedObjectName(hsm) + "-ingest-token"
}

// ingestTokenRef returns ref, a probe's or export's own ingestTokenSecretRef, when it is set;
// the managed token's Secret when hsm manages its repository; and nil otherwise.
func ingestTokenRef(ref *humiov1alpha1.SyntheticMonitorSecretKeyRef, hsm *humiov1alpha1.HumioSyntheticMonitor) *humiov1alpha1.SyntheticMonitorSecretKeyRef {
	if ref != nil || !hsm.Spec.ManagedRepository {
		return ref
	}
	return &humiov1alpha1.SyntheticMonitorSecretKeyRef{Name: managedTokenSecretName(hsm), Key: TokenFieldName}
}

// managedByMonitorAnnotation names, on a HumioRepository or HumioIngestToken the operator created
// for a monitor's managedRepository, the monitor it was created for. It is informational only.
const managedByMonitorAnnotation = "humio.com/synthetic-monitor"

// managedRetentionDays is the retention of a managed repository. The export events share it and
// feed the SLO dashboards, which look back up to 30 days.
const managedRetentionDays int32 = 30

// managedPlan is what a monitor with managedRepository needs the operator to create.
type managedPlan struct {
	// repository is set when some enabled probe or export lands in the managed repository.
	repository bool
	// token is set when an enabled ingest probe or export has no ingestTokenSecretRef of its own.
	token bool
	// tokenRepository is the repository the managed token is for: an ingest token can only write
	// to its own repository.
	tokenRepository string
}

// planManagedObjects works out which managed objects hsm needs. Explicit repositories and token
// refs always win; the managed repository is only used where none is named, and the managed
// token only where no probe or export has its own ref. The managed token can write to only one
// repository, so the ingest probe and export can share it only when they land in the same one.
func planManagedObjects(hsm *humiov1alpha1.HumioSyntheticMonitor) (managedPlan, error) {
	if !hsm.Spec.ManagedRepository {
		return managedPlan{}, nil
	}
	var plan managedPlan
	landsInManaged := func(override string) bool {
		return repositoryOrDefault(override, hsm) == managedObjectName(hsm)
	}

	var ingestTokenRepo, exportTokenRepo string
	if spec := hsm.Spec.IngestProbe; spec != nil && spec.Enabled {
		plan.repository = plan.repository || landsInManaged(spec.RepositoryName)
		if spec.IngestTokenSecretRef == nil {
			ingestTokenRepo = repositoryOrDefault(spec.RepositoryName, hsm)
		}
	}
	if spec := hsm.Spec.SearchProbe; spec != nil && spec.Enabled {
		plan.repository = plan.repository || landsInManaged(spec.RepositoryName)
	}
	if spec := hsm.Spec.LogScaleExport; spec != nil && spec.Enabled {
		plan.repository = plan.repository || landsInManaged(spec.RepositoryName)
		if spec.IngestTokenSecretRef == nil {
			exportTokenRepo = repositoryOrDefault(spec.RepositoryName, hsm)
		}
	}

	switch {
	case ingestTokenRepo != "" && exportTokenRepo != "" && ingestTokenRepo != exportTokenRepo:
		return managedPlan{}, fmt.Errorf("export uses the managed ingest token, which only writes to %s, but exports to %s: set logScaleExport.ingestTokenSecretRef", ingestTokenRepo, exportTokenRepo)
	case ingestTokenRepo != "":
		plan.token, plan.tokenRepository = true, ingestTokenRepo
	case exportTokenRepo != "":
		plan.token, plan.tokenRepository = true, exportTokenRepo
	}
	return plan, nil
}

// ensureManagedObjects creates the HumioRepository and HumioIngestToken hsm's managedRepository
// needs and does not have yet. It never changes or deletes one: an existing object for the same
// cluster (and, for the token, the same repository) is used as it is, and one for another is a
// config error, since taking it over could redirect someone else's data.
//
// repositoryReady reports whether the managed repository, when hsm needs it, exists in LogScale.
// Until it does, a probe that uses it would be rejected and counted as a config error, so the
// caller waits instead.
func (r *HumioSyntheticMonitorReconciler) ensureManagedObjects(ctx context.Context, hsm *humiov1alpha1.HumioSyntheticMonitor) (repositoryReady bool, err error) {
	plan, err := planManagedObjects(hsm)
	if err != nil {
		return false, err
	}
	repositoryReady = true
	if plan.repository {
		if repositoryReady, err = r.ensureManagedRepository(ctx, hsm); err != nil {
			return false, err
		}
	}
	if plan.token {
		if err := r.ensureManagedToken(ctx, hsm, plan.tokenRepository); err != nil {
			return false, err
		}
	}
	return repositoryReady, nil
}

// ensureManagedRepository creates hsm's managed HumioRepository when it does not exist, and
// reports whether the probes may use the repository: true once LogScale has had it. The first
// time the HumioRepository controller reports it Exists, the name is recorded in
// status.managedRepositoryCreated, and from then on it stays usable without another lookup. Its
// controller reports any LogScale error as NotFound, so reading the state again would turn an
// outage into a wait and hide it.
func (r *HumioSyntheticMonitorReconciler) ensureManagedRepository(ctx context.Context, hsm *humiov1alpha1.HumioSyntheticMonitor) (bool, error) {
	if hsm.Status.ManagedRepositoryCreated == managedObjectName(hsm) {
		return true, nil
	}
	existing := &humiov1alpha1.HumioRepository{}
	// The API server, not the cache: in WATCH_LABEL_SELECTOR mode the cache does not hold an
	// object without the selector label, and the cluster check below must see it.
	err := r.APIReader.Get(ctx, types.NamespacedName{Namespace: hsm.Namespace, Name: managedObjectName(hsm)}, existing)
	switch {
	case err == nil:
		if existing.Spec.ManagedClusterName != hsm.Spec.ManagedClusterName || existing.Spec.ExternalClusterName != hsm.Spec.ExternalClusterName {
			return false, fmt.Errorf("HumioRepository %s exists for another cluster; delete it or set spec.repositoryName", existing.Name)
		}
		if existing.Spec.Name != managedObjectName(hsm) {
			return false, fmt.Errorf("HumioRepository %s manages repository %s, not %s; delete it or set spec.repositoryName", existing.Name, existing.Spec.Name, managedObjectName(hsm))
		}
		if existing.Status.State != humiov1alpha1.HumioRepositoryStateExists {
			return false, nil
		}
		hsm.Status.ManagedRepositoryCreated = managedObjectName(hsm)
		return true, nil
	case !k8serrors.IsNotFound(err):
		return false, fmt.Errorf("reading managed HumioRepository %s: %w", managedObjectName(hsm), err)
	}

	days := managedRetentionDays
	repo := &humiov1alpha1.HumioRepository{
		ObjectMeta: managedObjectMeta(hsm),
		Spec: humiov1alpha1.HumioRepositorySpec{
			ManagedClusterName:  hsm.Spec.ManagedClusterName,
			ExternalClusterName: hsm.Spec.ExternalClusterName,
			Name:                managedObjectName(hsm),
			Retention:           humiov1alpha1.HumioRetention{TimeInDays: &days},
		},
	}
	// Another reconcile of this monitor may have created it since the read above.
	// A new HumioRepository is not in LogScale yet: its controller creates it there next.
	if err := r.Create(ctx, repo); k8serrors.IsAlreadyExists(err) {
		return false, nil
	} else if err != nil {
		return false, fmt.Errorf("creating managed HumioRepository %s: %w", repo.Name, err)
	}
	r.Log.Info("created managed HumioRepository", "name", repo.Name)
	return false, nil
}

// ensureManagedToken creates hsm's managed HumioIngestToken, for repository, when it does not exist.
func (r *HumioSyntheticMonitorReconciler) ensureManagedToken(ctx context.Context, hsm *humiov1alpha1.HumioSyntheticMonitor, repository string) error {
	existing := &humiov1alpha1.HumioIngestToken{}
	err := r.APIReader.Get(ctx, types.NamespacedName{Namespace: hsm.Namespace, Name: managedObjectName(hsm)}, existing)
	switch {
	case err == nil:
		if existing.Spec.ManagedClusterName != hsm.Spec.ManagedClusterName || existing.Spec.ExternalClusterName != hsm.Spec.ExternalClusterName {
			return fmt.Errorf("HumioIngestToken %s exists for another cluster; delete it or set ingestTokenSecretRef", existing.Name)
		}
		if existing.Spec.RepositoryName != repository {
			return fmt.Errorf("HumioIngestToken %s writes to repository %s, not %s; delete it or set ingestTokenSecretRef", existing.Name, existing.Spec.RepositoryName, repository)
		}
		if existing.Spec.TokenSecretName != managedTokenSecretName(hsm) {
			return fmt.Errorf("HumioIngestToken %s writes its token to Secret %q, not %s; delete it or set ingestTokenSecretRef", existing.Name, existing.Spec.TokenSecretName, managedTokenSecretName(hsm))
		}
		return nil
	case !k8serrors.IsNotFound(err):
		return fmt.Errorf("reading managed HumioIngestToken %s: %w", managedObjectName(hsm), err)
	}

	token := &humiov1alpha1.HumioIngestToken{
		ObjectMeta: managedObjectMeta(hsm),
		Spec: humiov1alpha1.HumioIngestTokenSpec{
			ManagedClusterName:  hsm.Spec.ManagedClusterName,
			ExternalClusterName: hsm.Spec.ExternalClusterName,
			Name:                managedObjectName(hsm),
			RepositoryName:      repository,
			TokenSecretName:     managedTokenSecretName(hsm),
		},
	}
	if err := r.Create(ctx, token); k8serrors.IsAlreadyExists(err) {
		return nil
	} else if err != nil {
		return fmt.Errorf("creating managed HumioIngestToken %s: %w", token.Name, err)
	}
	r.Log.Info("created managed HumioIngestToken", "name", token.Name, "repository", repository)
	return nil
}

// managedObjectMeta is the metadata of an object created for hsm's managedRepository: no owner,
// so deleting the monitor keeps it, and the monitor's labels, so that in WATCH_LABEL_SELECTOR
// mode the operator's cache, which filters Humio objects by label, sees it.
func managedObjectMeta(hsm *humiov1alpha1.HumioSyntheticMonitor) metav1.ObjectMeta {
	return metav1.ObjectMeta{
		Name:        managedObjectName(hsm),
		Namespace:   hsm.Namespace,
		Labels:      maps.Clone(hsm.Labels),
		Annotations: map[string]string{managedByMonitorAnnotation: hsm.Name},
	}
}

// managedTokenWait is how long the ingest probe waits before looking for the managed token's
// Secret again. The HumioIngestToken controller writes it seconds after the token is created.
const managedTokenWait = 5 * time.Second

// waitingForManagedToken reports whether err, from resolving the client of a probe or export whose
// own ingestTokenSecretRef is ownRef, means only that the managed token's Secret has not been
// written yet.
func waitingForManagedToken(hsm *humiov1alpha1.HumioSyntheticMonitor, ownRef *humiov1alpha1.SyntheticMonitorSecretKeyRef, err error) bool {
	return hsm.Spec.ManagedRepository && ownRef == nil && k8serrors.IsNotFound(err)
}

// ingestTokenOwnRef is the ingest probe's own ingestTokenSecretRef, or nil when it has none.
func ingestTokenOwnRef(hsm *humiov1alpha1.HumioSyntheticMonitor) *humiov1alpha1.SyntheticMonitorSecretKeyRef {
	if hsm.Spec.IngestProbe == nil {
		return nil
	}
	return hsm.Spec.IngestProbe.IngestTokenSecretRef
}

// waitingForManagedRepository reports whether a probe with the per-probe repositoryName override
// would use hsm's managed repository before it exists in LogScale.
func waitingForManagedRepository(hsm *humiov1alpha1.HumioSyntheticMonitor, ready bool, override string) bool {
	return !ready && repositoryOrDefault(override, hsm) == managedObjectName(hsm)
}

// ingestRepositoryOverride is the ingest probe's own repositoryName, or "" when it has none.
func ingestRepositoryOverride(hsm *humiov1alpha1.HumioSyntheticMonitor) string {
	if hsm.Spec.IngestProbe == nil {
		return ""
	}
	return hsm.Spec.IngestProbe.RepositoryName
}

// searchRepositoryOverride is the search probe's own repositoryName, or "" when it has none.
func searchRepositoryOverride(hsm *humiov1alpha1.HumioSyntheticMonitor) string {
	if hsm.Spec.SearchProbe == nil {
		return ""
	}
	return hsm.Spec.SearchProbe.RepositoryName
}

// ApplyManagedProbeDefaults gives a monitor with managedRepository the health, ingest and search
// probes and the export it leaves out, so that a spec with only a cluster and
// managedRepository: true monitors the cluster and exports the results to the managed repository.
// A section the spec has, even one with enabled: false, is left as it is. The values are the
// CRD's defaults for each field: the API
// server applies those only to sections that are present, and these are not, so they are filled
// in here, on the reconcile's in-memory copy. They are never written to the spec, which stays
// the user's.
func ApplyManagedProbeDefaults(hsm *humiov1alpha1.HumioSyntheticMonitor) {
	if !hsm.Spec.ManagedRepository {
		return
	}
	if hsm.Spec.HealthProbe == nil {
		hsm.Spec.HealthProbe = &humiov1alpha1.HealthProbeSpec{Enabled: true, IntervalSeconds: 30, TimeoutSeconds: 10}
	}
	if hsm.Spec.IngestProbe == nil {
		// Admission checks 2 × ingest interval > search maxDurationSeconds + 10 only for a written
		// ingest section, so the filled-in interval keeps it here: a search allowed to run longer
		// would otherwise push the ingest verify past its stale limit.
		interval := 60
		if search := hsm.Spec.SearchProbe; search != nil && search.Enabled && 2*interval <= search.MaxDurationSeconds+10 {
			interval = (search.MaxDurationSeconds+10)/2 + 1
		}
		hsm.Spec.IngestProbe = &humiov1alpha1.IngestProbeSpec{Enabled: true, IntervalSeconds: interval, TimeoutSeconds: 10, VerifyDelaySeconds: 5, MaxVerifyRetries: 6}
	}
	if hsm.Spec.SearchProbe == nil {
		hsm.Spec.SearchProbe = &humiov1alpha1.SearchProbeSpec{Enabled: true, IntervalSeconds: 900, SearchWindow: "1d", MaxDurationSeconds: 60, PollDelaySeconds: 2}
	}
	// No repository or token ref, so export uses the managed ones.
	if hsm.Spec.LogScaleExport == nil {
		hsm.Spec.LogScaleExport = &humiov1alpha1.LogScaleExportSpec{Enabled: true}
	}
}

// reportManagedWait sets Ready to the wait for the managed repository or the managed token's
// Secret, when there is one. A wait is shown only over a Ready that is healthy or not yet known,
// so it never hides a failing probe or a configuration error.
func (r *HumioSyntheticMonitorReconciler) reportManagedWait(hsm *humiov1alpha1.HumioSyntheticMonitor, repositoryReady bool, ingestConfigErr error) {
	var message string
	switch {
	case !repositoryReady:
		message = managedWaitPrefix + "repository " + managedObjectName(hsm)
	case ingestConfigErr != nil && waitingForManagedToken(hsm, ingestTokenOwnRef(hsm), ingestConfigErr):
		message = managedWaitPrefix + "ingest token Secret " + managedTokenSecretName(hsm)
	default:
		return
	}
	// updateReadyCondition leaves Ready as it was while a probe is pending, so it may still hold
	// the previous reconcile's wait, which is replaced like a healthy Ready.
	ready := meta.FindStatusCondition(hsm.Status.Conditions, humiov1alpha1.HumioSyntheticMonitorConditionTypeReady)
	if ready != nil && ready.Reason != humiov1alpha1.HumioSyntheticMonitorReasonReady && !strings.HasPrefix(ready.Message, managedWaitPrefix) {
		return
	}
	r.setReadyCondition(hsm, metav1.ConditionFalse, humiov1alpha1.HumioSyntheticMonitorReasonConfigError, message)
}

// managedWaitPrefix starts every Ready message that reportManagedWait sets.
const managedWaitPrefix = "waiting for the managed "
