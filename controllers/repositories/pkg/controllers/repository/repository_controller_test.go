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
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	api "github.com/kptdev/porch/api/porchconfig/v1alpha1"
	configtypes "github.com/kptdev/porch/config/types"
	"github.com/kptdev/porch/controllers/sharding"
	mockclient "github.com/kptdev/porch/test/mockery/mocks/external/sigs.k8s.io/controller-runtime/pkg/client"
	cachetypes "github.com/kptdev/porch/test/mockery/mocks/porch/pkg/cache/types"
	mockrepo "github.com/kptdev/porch/test/mockery/mocks/porch/pkg/repository"
)

// Test helpers

func setupMockStatusWriter(t *testing.T, mockClient *mockclient.MockClient, returnErr error) *mockclient.MockSubResourceWriter {
	mockStatusWriter := mockclient.NewMockSubResourceWriter(t)
	mockClient.EXPECT().Status().Return(mockStatusWriter).Maybe()
	mockStatusWriter.EXPECT().Patch(
		mock.Anything,
		mock.Anything,
		mock.Anything,
		mock.Anything,
		mock.Anything,
	).Return(returnErr).Maybe()
	return mockStatusWriter
}

func setupSuccessfulSync(t *testing.T, ctx context.Context, mockCache *cachetypes.MockCache, repo *api.Repository) *mockrepo.MockRepository {
	mockRepository := mockrepo.NewMockRepository(t)
	mockCache.EXPECT().OpenRepository(ctx, repo).Return(mockRepository, nil)
	mockCache.EXPECT().CheckRepositoryConnectivity(ctx, repo).Return(nil)
	mockCache.EXPECT().ValidateRepositoryHistory(ctx, repo).Return(nil)
	mockRepository.EXPECT().Refresh(ctx).Return(nil)
	mockRepository.EXPECT().ListPackageRevisions(ctx, mock.Anything).Return(nil, nil)
	mockRepository.EXPECT().BranchCommitHash(ctx).Return("abc123", nil)
	return mockRepository
}

func newTestReconciler(mockClient *mockclient.MockClient, mockCache *cachetypes.MockCache) *RepositoryReconciler {
	r := &RepositoryReconciler{
		Client: mockClient,
		Cache:  mockCache,
		Shard:  sharding.NewSharding(0, 1), // Start with sharding disabled
		Cfg: configtypes.RepositoryController{
			HealthCheckFrequency: configtypes.DurationFrom(5 * time.Minute),
			FullSyncFrequency:    configtypes.DurationFrom(1 * time.Hour),
		},
	}
	r.InitializeSyncLimiter()
	return r
}

func TestEnsureFinalizer(t *testing.T) {
	ctx := t.Context()

	tests := []struct {
		name        string
		repo        *api.Repository
		updateError error
		expectAdded bool
		expectError bool
	}{
		{
			name:        "adds finalizer when missing",
			repo:        createTestRepo("test-repo", "test-ns"),
			expectAdded: true,
		},
		{
			name: "finalizer already present",
			repo: func() *api.Repository {
				repo := createTestRepo("test-repo", "test-ns")
				controllerutil.AddFinalizer(repo, RepositoryFinalizer)
				return repo
			}(),
			expectAdded: false,
		},
		{
			name:        "update fails",
			repo:        createTestRepo("test-repo", "test-ns"),
			updateError: errors.New("update failed"),
			expectAdded: false,
			expectError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			repo := tt.repo.DeepCopy()
			mockClient := mockclient.NewMockClient(t)
			if !controllerutil.ContainsFinalizer(repo, RepositoryFinalizer) {
				mockClient.EXPECT().Patch(mock.Anything, mock.Anything, mock.Anything).Return(tt.updateError)
			}

			reconciler := &RepositoryReconciler{Client: mockClient}
			added, err := reconciler.ensureFinalizer(ctx, repo)

			if tt.expectError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
			assert.Equal(t, tt.expectAdded, added)
		})
	}
}

func TestReconcileNotFound(t *testing.T) {
	ctx := t.Context()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-repo", Namespace: "test-ns"}}

	mockClient := mockclient.NewMockClient(t)
	cache := cachetypes.NewMockCache(t)

	mockClient.EXPECT().Get(mock.Anything, req.NamespacedName, &api.Repository{}).Return(apierrors.NewNotFound(schema.GroupResource{}, "test-repo"))

	reconciler := &RepositoryReconciler{
		Client: mockClient,
		Cache:  cache,
	}

	result, err := reconciler.Reconcile(ctx, req)

	assert.NoError(t, err)
	assert.False(t, result.Requeue)
}

func TestReconcileGetError(t *testing.T) {
	ctx := t.Context()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-repo", Namespace: "test-ns"}}

	mockClient := mockclient.NewMockClient(t)
	cache := cachetypes.NewMockCache(t)

	mockClient.EXPECT().Get(mock.Anything, req.NamespacedName, &api.Repository{}).Return(errors.New("get failed"))

	reconciler := &RepositoryReconciler{
		Client: mockClient,
		Cache:  cache,
	}

	_, err := reconciler.Reconcile(ctx, req)

	assert.Error(t, err)
}

func TestReconcileCacheNil(t *testing.T) {
	ctx := t.Context()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-repo", Namespace: "test-ns"}}

	mockClient := mockclient.NewMockClient(t)

	reconciler := &RepositoryReconciler{
		Client: mockClient,
		Cache:  nil,
	}

	_, err := reconciler.Reconcile(ctx, req)

	assert.Error(t, err)
}

func TestPerformAsyncSync(t *testing.T) {
	ctx := t.Context()

	tests := []struct {
		name      string
		syncError error
	}{
		{
			name: "successful sync", syncError: nil,
		},
		{
			name:      "sync fails",
			syncError: errors.New("sync failed"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := createTestRepo("test-repo", "test-ns")
			mockClient := mockclient.NewMockClient(t)
			mockCache := cachetypes.NewMockCache(t)

			if tt.syncError != nil {
				// Connectivity and history run before OpenRepository now; they must
				// pass so the sync reaches (and fails at) the open step.
				mockCache.EXPECT().CheckRepositoryConnectivity(ctx, repo).Return(nil)
				mockCache.EXPECT().ValidateRepositoryHistory(ctx, repo).Return(nil)
				mockCache.EXPECT().OpenRepository(ctx, repo).Return(nil, tt.syncError)
			} else {
				setupSuccessfulSync(t, ctx, mockCache, repo)
			}

			setupMockStatusWriter(t, mockClient, nil)
			mockClient.EXPECT().Patch(mock.Anything, mock.Anything, mock.Anything).Return(nil).Maybe()

			r := &RepositoryReconciler{Client: mockClient, Cache: mockCache}
			sync := &Sync{reconciler: r}
			sync.PerformAsyncSync(ctx, repo)
		})
	}
}

func TestReconcileDecisionBranches(t *testing.T) {
	ctx := t.Context()

	tests := []struct {
		name          string
		repo          *api.Repository
		expectRequeue bool
		expectError   bool
	}{
		{
			name: "repo being deleted",
			repo: func() *api.Repository {
				repo := createTestRepo("test-repo", "test-ns")
				now := metav1.Now()
				repo.DeletionTimestamp = &now
				controllerutil.AddFinalizer(repo, RepositoryFinalizer)
				return repo
			}(),
			expectRequeue: false,
			expectError:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := tt.repo.DeepCopy()
			req := ctrl.Request{NamespacedName: types.NamespacedName{Name: repo.Name, Namespace: repo.Namespace}}

			mockClient := mockclient.NewMockClient(t)
			mockCache := cachetypes.NewMockCache(t)

			// Mock Get to return our repo
			mockClient.EXPECT().Get(
				mock.Anything,
				req.NamespacedName,
				mock.AnythingOfType("*v1alpha1.Repository"),
			).Run(func(
				ctx context.Context,
				key types.NamespacedName,
				obj client.Object,
				opts ...client.GetOption,
			) {
				if r, ok := obj.(*api.Repository); ok {
					*r = *repo
				}
			}).Return(nil)

			// Mock deletion flow
			if !repo.DeletionTimestamp.IsZero() {
				mockClient.EXPECT().List(
					mock.Anything,
					mock.Anything,
					mock.Anything,
				).Return(nil).Maybe()
				mockCache.EXPECT().CloseRepository(
					mock.Anything,
					repo,
					mock.Anything,
				).Return(nil).Maybe()
				mockClient.EXPECT().Update(
					mock.Anything,
					mock.Anything,
				).Return(nil).Maybe()
				mockClient.EXPECT().Patch(
					mock.Anything,
					mock.Anything,
					mock.Anything,
				).Return(nil).Maybe()
			}

			r := &RepositoryReconciler{
				Client: mockClient,
				Cache:  mockCache,
				Shard:  sharding.NewSharding(0, 1), // Start with sharding disabled
			}

			result, err := r.Reconcile(ctx, req)

			if tt.expectError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
			assert.Equal(t, tt.expectRequeue, result.Requeue)
		})
	}
}

func TestPerformHealthCheckSync(t *testing.T) {
	ctx := t.Context()

	tests := []struct {
		name            string
		connectivityErr error
	}{
		{
			name: "health check passes", connectivityErr: nil,
		},
		{
			name:            "health check fails",
			connectivityErr: errors.New("connection failed"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := createTestRepo("test-repo", "test-ns")
			mockClient := mockclient.NewMockClient(t)
			mockCache := cachetypes.NewMockCache(t)

			mockCache.EXPECT().CheckRepositoryConnectivity(ctx, repo).Return(tt.connectivityErr)
			setupMockStatusWriter(t, mockClient, nil)

			r := newTestReconciler(mockClient, mockCache)
			result, err := r.performHealthCheckSync(ctx, repo)

			assert.NoError(t, err)
			assert.NotZero(t, result.RequeueAfter)
		})
	}
}

func TestPerformOpenOnly(t *testing.T) {
	ctx := t.Context()

	t.Run("health check fails sets error and does not open or mark handled", func(t *testing.T) {
		repo := createTestRepo("test-repo", "test-ns")
		mockClient := mockclient.NewMockClient(t)
		mockCache := cachetypes.NewMockCache(t)

		// Health check fails → must set status (error) and must NOT call OpenRepository.
		mockCache.EXPECT().CheckRepositoryConnectivity(ctx, repo).Return(errors.New("connection refused"))
		setupMockStatusWriter(t, mockClient, nil)

		r := newTestReconciler(mockClient, mockCache)
		result, err := r.performOpenOnly(ctx, repo)

		assert.NoError(t, err)
		assert.NotZero(t, result.RequeueAfter)
		// Not marked cold-start-handled, so it retries open-only next time.
		_, seen := r.coldStartRepos.Load(repo.Namespace + "/" + repo.Name)
		assert.False(t, seen, "a failed health check must not mark the repo cold-start handled")
	})

	t.Run("health check passes opens repo and marks handled", func(t *testing.T) {
		repo := createTestRepo("test-repo", "test-ns")
		mockClient := mockclient.NewMockClient(t)
		mockCache := cachetypes.NewMockCache(t)

		mockCache.EXPECT().CheckRepositoryConnectivity(ctx, repo).Return(nil)
		mockCache.EXPECT().ValidateRepositoryHistory(ctx, repo).Return(nil)
		mockCache.EXPECT().OpenRepository(ctx, repo).Return(nil, nil)
		setupMockStatusWriter(t, mockClient, nil)

		r := newTestReconciler(mockClient, mockCache)
		result, err := r.performOpenOnly(ctx, repo)

		assert.NoError(t, err)
		assert.NotZero(t, result.RequeueAfter)
		_, seen := r.coldStartRepos.Load(repo.Namespace + "/" + repo.Name)
		assert.True(t, seen, "a successful open-only must mark the repo cold-start handled")
	})

	t.Run("history validation fails sets error and does not open or mark handled", func(t *testing.T) {
		repo := createTestRepo("test-repo", "test-ns")
		mockClient := mockclient.NewMockClient(t)
		mockCache := cachetypes.NewMockCache(t)

		// Connectivity passes but history validation fails (e.g. the repo was
		// rehomed to an unrelated remote while the controller was down). The guard
		// must reject BEFORE OpenRepository so no branch can be created/pushed to
		// the unrelated remote; OpenRepository is deliberately not EXPECTed, so the
		// test fails if it is called.
		mockCache.EXPECT().CheckRepositoryConnectivity(ctx, repo).Return(nil)
		mockCache.EXPECT().ValidateRepositoryHistory(ctx, repo).Return(
			errors.New("repository hash \"abc\" registered on the repository is not present in the history"))
		setupMockStatusWriter(t, mockClient, nil)

		r := newTestReconciler(mockClient, mockCache)
		result, err := r.performOpenOnly(ctx, repo)

		assert.NoError(t, err)
		assert.NotZero(t, result.RequeueAfter)
		_, seen := r.coldStartRepos.Load(repo.Namespace + "/" + repo.Name)
		assert.False(t, seen, "a failed history validation must not mark the repo cold-start handled")
	})

	t.Run("open fails sets error and does not mark handled", func(t *testing.T) {
		repo := createTestRepo("test-repo", "test-ns")
		mockClient := mockclient.NewMockClient(t)
		mockCache := cachetypes.NewMockCache(t)

		mockCache.EXPECT().CheckRepositoryConnectivity(ctx, repo).Return(nil)
		mockCache.EXPECT().ValidateRepositoryHistory(ctx, repo).Return(nil)
		mockCache.EXPECT().OpenRepository(ctx, repo).Return(nil, errors.New("open failed"))
		setupMockStatusWriter(t, mockClient, nil)

		r := newTestReconciler(mockClient, mockCache)
		result, err := r.performOpenOnly(ctx, repo)

		assert.NoError(t, err)
		assert.NotZero(t, result.RequeueAfter)
		_, seen := r.coldStartRepos.Load(repo.Namespace + "/" + repo.Name)
		assert.False(t, seen, "a failed open must not mark the repo cold-start handled")
	})

	t.Run("sync capacity exceeded requeues without opening", func(t *testing.T) {
		repo := createTestRepo("test-repo", "test-ns")
		mockClient := mockclient.NewMockClient(t)
		mockCache := cachetypes.NewMockCache(t)

		// No cache calls expected: the limiter is full so we must requeue before
		// doing any git network I/O.
		r := &RepositoryReconciler{
			Cfg: configtypes.RepositoryController{
				MaxConcurrentSyncs: 1,
			},
			Client: mockClient, Cache: mockCache,
		}
		r.InitializeSyncLimiter()
		r.syncLimiter <- struct{}{} // Fill the single slot.

		result, err := r.performOpenOnly(ctx, repo)

		assert.NoError(t, err)
		// Short fixed requeue since a slot frees quickly.
		assert.Equal(t, time.Second, result.RequeueAfter)
		_, seen := r.coldStartRepos.Load(repo.Namespace + "/" + repo.Name)
		assert.False(t, seen, "capacity-exceeded must not mark the repo cold-start handled")
		<-r.syncLimiter // Clean up.
	})
}

func TestPerformFullSync(t *testing.T) {
	ctx := t.Context()
	repo := createTestRepo("test-repo", "test-ns")

	t.Run("capacity exceeded", func(t *testing.T) {
		mockClient := mockclient.NewMockClient(t)
		// No status writes expected: a repo waiting for a slot leaves status untouched.

		r := &RepositoryReconciler{
			Cfg: configtypes.RepositoryController{
				MaxConcurrentSyncs: 1,
			},
			Client: mockClient,
		}
		r.InitializeSyncLimiter()
		r.syncLimiter <- struct{}{} // Fill the limiter

		result, err := r.performFullSync(ctx, repo)

		assert.NoError(t, err)
		assert.GreaterOrEqual(t, result.RequeueAfter, syncCapacityRetryMin)
		assert.Less(t, result.RequeueAfter, syncCapacityRetryMin+syncCapacityRetryJitter)
		<-r.syncLimiter // Clean up
	})

	t.Run("status update error", func(t *testing.T) {
		mockClient := mockclient.NewMockClient(t)
		setupMockStatusWriter(t, mockClient, errors.New("status update failed"))

		r := &RepositoryReconciler{Client: mockClient}
		r.InitializeSyncLimiter()

		_, err := r.performFullSync(ctx, repo)
		assert.Error(t, err)
		assert.Empty(t, r.syncLimiter, "slot must be released when the status update fails")
	})
}

func TestPerformAsyncSyncEdgeCases(t *testing.T) {
	ctx := t.Context()

	t.Run("clear flag error", func(t *testing.T) {
		repo := createTestRepo("test-repo", "test-ns")
		repo.Spec.Sync = &api.RepositorySync{RunOnceAt: &metav1.Time{Time: time.Now()}}

		mockClient := mockclient.NewMockClient(t)
		mockCache := cachetypes.NewMockCache(t)

		setupSuccessfulSync(t, ctx, mockCache, repo)
		setupMockStatusWriter(t, mockClient, nil)
		mockClient.EXPECT().Patch(mock.Anything, mock.Anything, mock.Anything).Return(errors.New("patch failed"))

		r := &RepositoryReconciler{Client: mockClient, Cache: mockCache}
		sync := &Sync{reconciler: r}
		sync.PerformAsyncSync(ctx, repo)
	})

	t.Run("repo deleted during sync", func(t *testing.T) {
		repo := createTestRepo("test-repo", "test-ns")
		mockClient := mockclient.NewMockClient(t)
		mockCache := cachetypes.NewMockCache(t)

		setupSuccessfulSync(t, ctx, mockCache, repo)
		setupMockStatusWriter(t, mockClient, apierrors.NewNotFound(schema.GroupResource{}, "test-repo"))

		r := &RepositoryReconciler{Client: mockClient, Cache: mockCache}
		sync := &Sync{reconciler: r}
		sync.PerformAsyncSync(ctx, repo)
	})
}

func TestReconcileSyncInProgress(t *testing.T) {
	ctx := t.Context()
	repo := createTestRepo("test-repo", "test-ns")
	controllerutil.AddFinalizer(repo, RepositoryFinalizer)
	// Set status to indicate sync in progress
	repo.Status.Conditions = []metav1.Condition{{
		Type:               api.RepositoryReady,
		Status:             metav1.ConditionFalse,
		Reason:             api.ReasonReconciling,
		LastTransitionTime: metav1.Now(),
	}}

	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: repo.Name, Namespace: repo.Namespace}}
	mockClient := mockclient.NewMockClient(t)
	mockCache := cachetypes.NewMockCache(t)

	mockClient.EXPECT().Get(mock.Anything, req.NamespacedName, mock.AnythingOfType("*v1alpha1.Repository")).Run(func(
		ctx context.Context, key types.NamespacedName, obj client.Object, opts ...client.GetOption,
	) {
		if r, ok := obj.(*api.Repository); ok {
			*r = *repo
		}
	}).Return(nil)

	setupMockStatusWriter(t, mockClient, nil)

	r := newTestReconciler(mockClient, mockCache)
	result, err := r.Reconcile(ctx, req)

	assert.NoError(t, err)
	assert.True(t, result.Requeue)
	assert.Equal(t, time.Duration(0), result.RequeueAfter)
}

// Regression: a repo rejected for sync capacity used to be marked Ready=False/Error,
// which blocked its full sync until the 30s error-retry interval had elapsed.
func TestSyncCapacityRejectionDoesNotBlockNextSync(t *testing.T) {
	ctx := t.Context()
	stale := metav1.NewTime(time.Now().Add(-2 * time.Hour))

	newRepo := createTestRepo("new-repo", "test-ns")

	scheduledRepo := createTestRepo("scheduled-repo", "test-ns")
	scheduledRepo.Status.ObservedGeneration = scheduledRepo.Generation
	scheduledRepo.Status.LastFullSyncTime = &stale
	scheduledRepo.Status.Conditions = []metav1.Condition{{
		Type:               api.RepositoryReady,
		Status:             metav1.ConditionTrue,
		Reason:             api.ReasonReady,
		LastTransitionTime: stale,
	}}

	for name, repo := range map[string]*api.Repository{
		"new repository":      newRepo,
		"scheduled full sync": scheduledRepo,
	} {
		t.Run(name, func(t *testing.T) {
			// No status expectations: any status write fails the test.
			mockClient := mockclient.NewMockClient(t)
			r := newTestReconciler(mockClient, cachetypes.NewMockCache(t))
			r.Cfg.MaxConcurrentSyncs = 1
			r.InitializeSyncLimiter()
			r.coldStartRepos.Store(repo.Namespace+"/"+repo.Name, true)
			before := repo.DeepCopy()

			assert.Equal(t, OperationFullSync, r.determineSyncDecision(ctx, repo).Type)

			r.syncLimiter <- struct{}{}
			result, err := r.performFullSync(ctx, repo)
			assert.NoError(t, err)
			assert.Less(t, result.RequeueAfter, syncCapacityRetryMin+syncCapacityRetryJitter)
			assert.Len(t, r.syncLimiter, 1, "rejected sync must not hold a slot")
			assert.Equal(t, before.Status, repo.Status, "rejected sync must not change status")
			<-r.syncLimiter

			decision := r.determineSyncDecision(ctx, repo)
			assert.Equal(t, OperationFullSync, decision.Type)
			assert.True(t, decision.SyncNecessary)
		})
	}
}

// Regression: a recovered repo that could not get a sync slot must keep its
// Error status, so the catch-up sync is retried rather than deferred to the schedule.
func TestSyncCapacityRejectionKeepsErrorRecoveryPending(t *testing.T) {
	ctx := t.Context()
	recent := metav1.NewTime(time.Now().Add(-10 * time.Minute))

	repo := createTestRepo("recovering-repo", "test-ns")
	repo.Status.ObservedGeneration = repo.Generation
	repo.Status.LastFullSyncTime = &recent
	repo.Status.Conditions = []metav1.Condition{{
		Type:               api.RepositoryReady,
		Status:             metav1.ConditionFalse,
		Reason:             api.ReasonError,
		Message:            "error",
		LastTransitionTime: recent,
	}}

	// No status expectations: any status write fails the test.
	mockClient := mockclient.NewMockClient(t)
	mockCache := cachetypes.NewMockCache(t)
	mockCache.EXPECT().CheckRepositoryConnectivity(ctx, repo).Return(nil)

	r := newTestReconciler(mockClient, mockCache)
	r.Cfg.MaxConcurrentSyncs = 1
	r.InitializeSyncLimiter()
	r.coldStartRepos.Store(repo.Namespace+"/"+repo.Name, true)
	before := repo.DeepCopy()

	decision := r.determineSyncDecision(ctx, repo)
	assert.Equal(t, OperationHealthCheck, decision.Type)
	assert.True(t, decision.SyncNecessary)

	r.syncLimiter <- struct{}{}
	result, err := r.performHealthCheckSync(ctx, repo)
	assert.NoError(t, err)
	assert.Less(t, result.RequeueAfter, syncCapacityRetryMin+syncCapacityRetryJitter)
	assert.Equal(t, before.Status, repo.Status, "rejected catch-up must not change status")
	<-r.syncLimiter

	decision = r.determineSyncDecision(ctx, repo)
	assert.Equal(t, OperationHealthCheck, decision.Type)
	assert.True(t, decision.SyncNecessary, "catch-up must still be due")
}

func shardTestRepos(n int) []api.Repository {
	repos := make([]api.Repository, n)
	for i := range repos {
		repos[i] = api.Repository{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: fmt.Sprintf("repo-%d", i)}}
	}
	return repos
}

// Only repositories whose owner changed for this shard are re-queued; the rest are untouched.
func TestMovedRepositories(t *testing.T) {
	shard := sharding.NewSharding(1, 2)
	repos := shardTestRepos(200)

	moved := movedRepositories(shard, repos, 2, 3)

	assert.NotEmpty(t, moved)
	assert.Less(t, len(moved), len(repos))
	for _, repo := range moved {
		assert.NotEqual(t, shard.OwnedAt(repo.Namespace, repo.Name, 2), shard.OwnedAt(repo.Namespace, repo.Name, 3), repo.Name)
	}
	assert.Empty(t, movedRepositories(shard, repos, 3, 3))
}

func TestMovedRepositoryRequestsReturnsEachMovedRepository(t *testing.T) {
	repos := shardTestRepos(100)
	mockClient := mockclient.NewMockClient(t)
	mockClient.EXPECT().List(mock.Anything, mock.AnythingOfType("*v1alpha1.RepositoryList")).
		Run(func(_ context.Context, list client.ObjectList, _ ...client.ListOption) {
			list.(*api.RepositoryList).Items = repos
		}).Return(nil)
	r := &RepositoryReconciler{Client: mockClient, Shard: sharding.NewSharding(0, 3)}

	var got []string
	for _, req := range r.movedRepositoryRequests(context.Background(), 2, 3) {
		got = append(got, req.Name)
	}
	var want []string
	for _, repo := range movedRepositories(r.Shard, repos, 2, 3) {
		want = append(want, repo.Name)
	}
	assert.Equal(t, want, got)
}

// A lost repository is evicted (handle only, stored data kept) and becomes a cold start if regained.
func TestReleaseRepositoryEvictsHandleAndResetsColdStart(t *testing.T) {
	repo := &api.Repository{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "repo"}}
	mockCache := cachetypes.NewMockCache(t) // no CloseRepository expectation: stored data must not be deleted
	mockCache.EXPECT().EvictCachedRepository(mock.Anything, "ns", "repo").Return(nil)
	r := &RepositoryReconciler{Cache: mockCache, Shard: sharding.NewSharding(0, 2)}
	r.coldStartRepos.Store("ns/repo", true)

	r.releaseRepository(context.Background(), repo)

	_, seen := r.coldStartRepos.Load("ns/repo")
	assert.False(t, seen)
}

func TestColdOpenLimiterIsOffByDefault(t *testing.T) {
	r := &RepositoryReconciler{Cfg: configtypes.RepositoryController{MaxConcurrentSyncs: 10}}
	r.InitializeSyncLimiter()
	assert.Nil(t, r.coldOpenLimiter)

	r = &RepositoryReconciler{Cfg: configtypes.RepositoryController{MaxConcurrentSyncs: 10, MaxConcurrentColdOpens: 3}}
	r.InitializeSyncLimiter()
	assert.Equal(t, 3, cap(r.coldOpenLimiter))
	for i := 0; i < 50; i++ {
		d := coldOpenRetryAfter()
		assert.GreaterOrEqual(t, d, 2*time.Second)
		assert.Less(t, d, 5*time.Second)
	}
}
