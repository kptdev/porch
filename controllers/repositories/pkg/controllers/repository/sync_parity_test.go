// Copyright 2026 The kpt Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package repository

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	porchv1alpha2 "github.com/kptdev/porch/api/porch/v1alpha2"
	configapi "github.com/kptdev/porch/api/porchconfig/v1alpha1"
	cachetypes "github.com/kptdev/porch/test/mockery/mocks/porch/pkg/cache/types"
	mockrepo "github.com/kptdev/porch/test/mockery/mocks/porch/pkg/repository"
)

// These tests pin the sync decisions and status bookkeeping for repositories that do NOT use the
// v1alpha2 migration annotation. They are written to pass unchanged on main, so they show that the
// migration work does not alter how ordinary repositories sync.

func TestDetermineSyncDecision_NonMigratingRepoParity(t *testing.T) {
	past := metav1.NewTime(time.Now().Add(-time.Minute).Truncate(time.Second))
	future := metav1.NewTime(time.Now().Add(time.Hour).Truncate(time.Second))
	inState := func(status metav1.ConditionStatus, reason string, age time.Duration) func(*configapi.Repository) {
		return func(r *configapi.Repository) {
			r.Status.Conditions[0].Status = status
			r.Status.Conditions[0].Reason = reason
			r.Status.Conditions[0].Message = "boom"
			r.Status.Conditions[0].LastTransitionTime = metav1.NewTime(time.Now().Add(-age))
		}
	}

	tests := []struct {
		name          string
		mutate        func(*configapi.Repository)
		coldStart     bool
		wantType      OperationType
		wantNecessary bool
		wantBackoff   bool
	}{
		{name: "nothing due", wantType: OperationHealthCheck},
		{
			name: "full sync due",
			mutate: func(r *configapi.Repository) {
				r.Status.LastFullSyncTime = &metav1.Time{Time: time.Now().Add(-2 * time.Hour)}
			},
			wantType: OperationFullSync, wantNecessary: true,
		},
		{
			name: "health check due",
			mutate: func(r *configapi.Repository) {
				r.Status.Conditions[0].LastTransitionTime = metav1.NewTime(time.Now().Add(-time.Hour))
			},
			wantType: OperationHealthCheck, wantNecessary: true,
		},
		{
			name:     "spec changed",
			mutate:   func(r *configapi.Repository) { r.Generation = 3 },
			wantType: OperationFullSync, wantNecessary: true,
		},
		{
			name: "runOnceAt due and unobserved",
			mutate: func(r *configapi.Repository) {
				r.Spec.Sync = &configapi.RepositorySync{RunOnceAt: &past}
			},
			wantType: OperationFullSync, wantNecessary: true,
		},
		{
			name: "runOnceAt due and already observed",
			mutate: func(r *configapi.Repository) {
				r.Spec.Sync = &configapi.RepositorySync{RunOnceAt: &past}
				r.Status.ObservedRunOnceAt = &past
			},
			wantType: OperationHealthCheck,
		},
		{
			name: "runOnceAt in the future blocks a due scheduled sync",
			mutate: func(r *configapi.Repository) {
				r.Spec.Sync = &configapi.RepositorySync{RunOnceAt: &future}
				r.Status.LastFullSyncTime = &metav1.Time{Time: time.Now().Add(-2 * time.Hour)}
			},
			wantType: OperationHealthCheck,
		},
		{
			name:     "error retry is a health check, never a full sync",
			mutate:   inState(metav1.ConditionFalse, configapi.ReasonError, time.Hour),
			wantType: OperationHealthCheck, wantNecessary: true,
		},
		{
			name:     "error not yet due for retry",
			mutate:   inState(metav1.ConditionFalse, configapi.ReasonError, 0),
			wantType: OperationHealthCheck,
		},
		{
			name:     "sync in progress waits with backoff",
			mutate:   inState(metav1.ConditionFalse, configapi.ReasonReconciling, 0),
			wantType: OperationHealthCheck, wantBackoff: true,
		},
		{
			name:     "stale in-progress sync is retried",
			mutate:   inState(metav1.ConditionFalse, configapi.ReasonReconciling, time.Hour),
			wantType: OperationHealthCheck, wantNecessary: true,
		},
		{name: "cold start opens only", coldStart: true, wantType: OperationOpenOnly, wantNecessary: true},
		{
			name: "cold start with a pending spec change still syncs", coldStart: true,
			mutate:   func(r *configapi.Repository) { r.Generation = 3 },
			wantType: OperationFullSync, wantNecessary: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := syncedRepo("", nil)
			// Baseline: the last status update is recent, so no health check is due.
			repo.Status.Conditions[0].LastTransitionTime = metav1.NewTime(time.Now().Add(-time.Minute))
			if tt.mutate != nil {
				tt.mutate(repo)
			}
			r := &RepositoryReconciler{HealthCheckFrequency: 5 * time.Minute, FullSyncFrequency: time.Hour}
			if !tt.coldStart {
				r.coldStartRepos.Store(repo.Namespace+"/"+repo.Name, true)
			}

			decision := r.determineSyncDecision(context.Background(), repo)

			assert.Equal(t, tt.wantType, decision.Type)
			assert.Equal(t, tt.wantNecessary, decision.SyncNecessary)
			assert.Equal(t, tt.wantBackoff, decision.UseExponentialBackoff)
		})
	}
}

// HandleSync bookkeeping for a repo that is not migrating.
func TestHandleSync_NonMigratingRepoBookkeeping(t *testing.T) {
	past := metav1.NewTime(time.Now().Add(-time.Minute).Truncate(time.Second))
	tests := []struct {
		name         string
		spec         *configapi.RepositorySync
		observed     *metav1.Time
		wantObserved *metav1.Time
	}{
		{name: "scheduled sync leaves it unset"},
		{name: "due runOnceAt is recorded", spec: &configapi.RepositorySync{RunOnceAt: &past}, wantObserved: &past},
		{name: "removed runOnceAt is cleared", observed: &past},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			repo := syncedRepo("", nil)
			repo.Spec.Sync = tt.spec
			repo.Status.ObservedRunOnceAt = tt.observed
			mockCache := cachetypes.NewMockCache(t)
			setupSuccessfulSync(t, ctx, mockCache, repo)
			r := &RepositoryReconciler{Cache: mockCache, FullSyncFrequency: time.Hour}

			result := (&Sync{reconciler: r}).HandleSync(ctx, repo)

			require.NoError(t, result.Error)
			assert.Equal(t, RepositoryStatusReady, result.Status)
			assert.Equal(t, tt.wantObserved, repo.Status.ObservedRunOnceAt)
			assert.Equal(t, tt.wantObserved != nil, result.RunOnceObserved)
			assert.Equal(t, repo.Generation, repo.Status.ObservedGeneration)
			assert.NotNil(t, repo.Status.LastFullSyncTime)
		})
	}
}

// A migration that fails, is retried by the health check, and then succeeds ends with the
// observed state recorded exactly once, at the point of success.
func TestMigrationFailureRecoversThroughHealthCheck(t *testing.T) {
	ctx := context.Background()
	repo := syncedRepo(configapi.AnnotationValueMigrationEnabled, ptr.To(false))
	repo.Spec = createTestRepo(repo.Name, repo.Namespace).Spec
	repo.Spec.Type = configapi.RepositoryTypeGit
	repo.Spec.Git = createTestRepo(repo.Name, repo.Namespace).Spec.Git
	r := &RepositoryReconciler{CreateV1Alpha2Rpkg: true, cacheType: "DB", HealthCheckFrequency: 5 * time.Minute, FullSyncFrequency: time.Hour}
	r.coldStartRepos.Store(repo.Namespace+"/"+repo.Name, true)

	// 1. The annotation flip starts a full sync.
	require.Equal(t, OperationFullSync, r.determineSyncDecision(ctx, repo).Type)

	// 2. The migration fails: the sync errors and the observed value is kept.
	failCache := cachetypes.NewMockCache(t)
	failRepo := mockrepo.NewMockRepository(t)
	failCache.EXPECT().CheckRepositoryConnectivity(ctx, repo).Return(nil)
	failCache.EXPECT().ValidateRepositoryHistory(ctx, repo).Return(nil)
	failCache.EXPECT().OpenRepository(ctx, repo).Return(failRepo, nil)
	failRepo.EXPECT().Refresh(ctx).Return(nil)
	failRepo.EXPECT().ListPackageRevisions(ctx, mock.Anything).Return(nil, nil)
	failCache.EXPECT().ListPackageRevisions(ctx, mock.Anything).Return(nil, errors.New("db down"))
	r.Cache = failCache
	failed := (&Sync{reconciler: r}).HandleSync(ctx, repo)
	require.Error(t, failed.Error)
	require.False(t, *repo.Status.ObservedV1Alpha2Migration)

	// The controller records the failure on the Ready condition.
	repo.Status.Conditions[0].Status = metav1.ConditionFalse
	repo.Status.Conditions[0].Reason = configapi.ReasonError
	repo.Status.Conditions[0].Message = failed.Error.Error()
	repo.Status.Conditions[0].LastTransitionTime = metav1.Now()

	// 3. Not yet due: nothing runs, in particular no full sync loop.
	d := r.determineSyncDecision(ctx, repo)
	assert.False(t, d.SyncNecessary)
	assert.NotEqual(t, OperationFullSync, d.Type)

	// 4. Once the retry is due the decision is a health check, not a full sync. In the controller,
	// performHealthCheckSync then clears the error and launches the full sync itself.
	repo.Status.Conditions[0].LastTransitionTime = metav1.NewTime(time.Now().Add(-time.Hour))
	d = r.determineSyncDecision(ctx, repo)
	assert.Equal(t, OperationHealthCheck, d.Type)
	assert.True(t, d.SyncNecessary)

	// 5. With the error cleared, the still-pending migration change asks for a full sync.
	repo.Status.Conditions[0].Status = metav1.ConditionTrue
	repo.Status.Conditions[0].Reason = configapi.ReasonReady
	repo.Status.Conditions[0].Message = ""
	repo.Status.Conditions[0].LastTransitionTime = metav1.Now()
	assert.Equal(t, OperationFullSync, r.determineSyncDecision(ctx, repo).Type)

	// 6. The full sync now succeeds and records the state.
	scheme := runtime.NewScheme()
	require.NoError(t, configapi.AddToScheme(scheme))
	require.NoError(t, porchv1alpha2.AddToScheme(scheme))
	okCache := cachetypes.NewMockCache(t)
	setupSuccessfulSync(t, ctx, okCache, repo)
	okCache.EXPECT().ListPackageRevisions(ctx, mock.Anything).Return(nil, nil)
	r.Cache = okCache
	r.Client = fake.NewClientBuilder().WithScheme(scheme).Build()
	ok := (&Sync{reconciler: r}).HandleSync(ctx, repo)
	require.NoError(t, ok.Error)
	require.True(t, *repo.Status.ObservedV1Alpha2Migration)

	// 7. Settled: no further sync is requested.
	assert.NotEqual(t, OperationFullSync, r.determineSyncDecision(ctx, repo).Type)
}
