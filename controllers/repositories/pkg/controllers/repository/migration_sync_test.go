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
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"

	configapi "github.com/kptdev/porch/api/porchconfig/v1alpha1"
	mockclient "github.com/kptdev/porch/test/mockery/mocks/external/sigs.k8s.io/controller-runtime/pkg/client"
	cachetypes "github.com/kptdev/porch/test/mockery/mocks/porch/pkg/cache/types"
	mockrepo "github.com/kptdev/porch/test/mockery/mocks/porch/pkg/repository"
)

// syncedRepo is a clean, recently synced repo with the given annotation value and recorded migration state.
func syncedRepo(annotation string, observed *bool) *configapi.Repository {
	now := time.Now()
	repo := repoWithAnnotation(annotation)
	repo.Generation = 2
	repo.Status = configapi.RepositoryStatus{
		LastFullSyncTime:          &metav1.Time{Time: now.Add(-5 * time.Minute)},
		ObservedGeneration:        2,
		ObservedV1Alpha2Migration: observed,
		Conditions: []metav1.Condition{{
			Type:               configapi.RepositoryReady,
			Status:             metav1.ConditionTrue,
			Reason:             configapi.ReasonReady,
			LastTransitionTime: metav1.NewTime(now.Add(-5 * time.Minute)),
		}},
	}
	return repo
}

func TestDetermineSyncDecision_MigrationAnnotation(t *testing.T) {
	enabled := configapi.AnnotationValueMigrationEnabled
	tests := []struct {
		name       string
		annotation string
		observed   *bool
		coldStart  bool
		inError    bool
		wantFull   bool
	}{
		{name: "annotation added", annotation: enabled, observed: ptr.To(false), wantFull: true},
		{name: "annotation removed", observed: ptr.To(true), wantFull: true},
		{name: "annotated and recorded", annotation: enabled, observed: ptr.To(true)},
		{name: "not annotated and recorded", observed: ptr.To(false)},
		{name: "not recorded yet", annotation: enabled},
		{name: "annotation added before a restart", annotation: enabled, observed: ptr.To(false), coldStart: true, wantFull: true},
		{name: "annotation added while in error", annotation: enabled, observed: ptr.To(false), inError: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := syncedRepo(tt.annotation, tt.observed)
			if tt.inError {
				// Failed just now: the retry health check is not due yet.
				repo.Status.Conditions[0].Status = metav1.ConditionFalse
				repo.Status.Conditions[0].Reason = configapi.ReasonError
				repo.Status.Conditions[0].Message = "v1alpha2 migration: discovering v1alpha1 revisions: db down"
				repo.Status.Conditions[0].LastTransitionTime = metav1.Now()
			}
			r := &RepositoryReconciler{HealthCheckFrequency: 5 * time.Minute, FullSyncFrequency: time.Hour}
			if !tt.coldStart {
				r.coldStartRepos.Store(repo.Namespace+"/"+repo.Name, true)
			}

			decision := r.determineSyncDecision(context.Background(), repo)

			if tt.wantFull {
				assert.Equal(t, OperationFullSync, decision.Type)
				assert.True(t, decision.SyncNecessary)
			} else {
				assert.NotEqual(t, OperationFullSync, decision.Type)
			}
		})
	}
}

// A sync already running finishes first; the change is picked up by the next reconcile.
func TestDetermineSyncDecision_MigrationAnnotationWaitsForRunningSync(t *testing.T) {
	repo := syncedRepo(configapi.AnnotationValueMigrationEnabled, ptr.To(false))
	repo.Status.Conditions[0].Status = metav1.ConditionFalse
	repo.Status.Conditions[0].Reason = configapi.ReasonReconciling
	repo.Status.Conditions[0].LastTransitionTime = metav1.Now()
	r := &RepositoryReconciler{HealthCheckFrequency: 5 * time.Minute, FullSyncFrequency: time.Hour}
	r.coldStartRepos.Store(repo.Namespace+"/"+repo.Name, true)

	decision := r.determineSyncDecision(context.Background(), repo)

	assert.False(t, decision.SyncNecessary)
}

func TestMigrationAnnotationChanged(t *testing.T) {
	enabled := configapi.AnnotationValueMigrationEnabled
	tests := []struct {
		name     string
		old, new string
		want     bool
	}{
		{name: "added", new: enabled, want: true},
		{name: "removed", old: enabled, want: true},
		{name: "unchanged", old: enabled, new: enabled},
		{name: "absent", old: "", new: ""},
		{name: "not true", old: "", new: "false"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := event.UpdateEvent{ObjectOld: repoWithAnnotation(tt.old), ObjectNew: repoWithAnnotation(tt.new)}
			assert.Equal(t, tt.want, migrationAnnotationChanged(e))
		})
	}
}

func TestHandleSync_RecordsMigrationState(t *testing.T) {
	ctx := context.Background()
	repo := syncedRepo("", ptr.To(true))
	mockCache := cachetypes.NewMockCache(t)
	setupSuccessfulSync(t, ctx, mockCache, repo)
	r := &RepositoryReconciler{Cache: mockCache, FullSyncFrequency: time.Hour}

	result := (&Sync{reconciler: r}).HandleSync(ctx, repo)

	require.NoError(t, result.Error)
	require.NotNil(t, repo.Status.ObservedV1Alpha2Migration)
	assert.False(t, *repo.Status.ObservedV1Alpha2Migration)
}

// Reconcile must not overwrite the Reconciling status of a running sync, or the next reconcile starts a second one.
func TestReconcile_SyncInProgressLeavesStatusAlone(t *testing.T) {
	ctx := context.Background()
	repo := syncedRepo(configapi.AnnotationValueMigrationEnabled, ptr.To(false))
	controllerutil.AddFinalizer(repo, RepositoryFinalizer)
	repo.Status.Conditions[0].Status = metav1.ConditionFalse
	repo.Status.Conditions[0].Reason = configapi.ReasonReconciling
	repo.Status.Conditions[0].LastTransitionTime = metav1.Now()

	mockClient := mockclient.NewMockClient(t) // no Status() expectation: a status write fails the test
	mockClient.EXPECT().Get(mock.Anything, mock.Anything, mock.AnythingOfType("*v1alpha1.Repository")).
		Run(func(_ context.Context, _ types.NamespacedName, obj client.Object, _ ...client.GetOption) {
			*obj.(*configapi.Repository) = *repo.DeepCopy()
		}).Return(nil)
	r := newTestReconciler(mockClient, cachetypes.NewMockCache(t))
	r.coldStartRepos.Store(repo.Namespace+"/"+repo.Name, true)
	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: repo.Namespace, Name: repo.Name}}

	for i := 0; i < 2; i++ {
		result, err := r.Reconcile(ctx, req)
		require.NoError(t, err)
		assert.True(t, result.Requeue, "reconcile %d", i)
	}
}

func TestSyncRepository_MigrationFailureFailsTheSync(t *testing.T) {
	ctx := context.Background()
	repo := syncedRepo(configapi.AnnotationValueMigrationEnabled, ptr.To(false))
	repo.Spec = createTestRepo(repo.Name, repo.Namespace).Spec
	repo.Spec.Type = configapi.RepositoryTypeGit
	mockCache := cachetypes.NewMockCache(t)
	mockRepository := mockrepo.NewMockRepository(t)
	mockCache.EXPECT().CheckRepositoryConnectivity(ctx, repo).Return(nil)
	mockCache.EXPECT().ValidateRepositoryHistory(ctx, repo).Return(nil)
	mockCache.EXPECT().OpenRepository(ctx, repo).Return(mockRepository, nil)
	mockRepository.EXPECT().Refresh(ctx).Return(nil)
	mockRepository.EXPECT().ListPackageRevisions(ctx, mock.Anything).Return(nil, nil)
	mockCache.EXPECT().ListPackageRevisions(ctx, mock.Anything).Return(nil, errors.New("db down"))
	r := &RepositoryReconciler{Cache: mockCache, CreateV1Alpha2Rpkg: true, cacheType: "DB", FullSyncFrequency: time.Hour}

	result := (&Sync{reconciler: r}).HandleSync(ctx, repo)

	require.Error(t, result.Error)
	assert.Contains(t, result.Error.Error(), "v1alpha2 migration")
	assert.False(t, *repo.Status.ObservedV1Alpha2Migration, "the previous migration state is kept until migration succeeds")
}

func TestHandleSync_RunOnceAt(t *testing.T) {
	tests := []struct {
		name         string
		offset       time.Duration
		wantObserved bool
	}{
		{name: "due", offset: -time.Minute, wantObserved: true},
		{name: "in the future stays pending", offset: time.Hour},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			repo := syncedRepo("", ptr.To(false))
			runOnceAt := metav1.NewTime(time.Now().Add(tt.offset).Truncate(time.Second))
			repo.Spec.Sync = &configapi.RepositorySync{RunOnceAt: &runOnceAt}
			mockCache := cachetypes.NewMockCache(t)
			setupSuccessfulSync(t, ctx, mockCache, repo)
			r := &RepositoryReconciler{Cache: mockCache, FullSyncFrequency: time.Hour}

			result := (&Sync{reconciler: r}).HandleSync(ctx, repo)

			require.NoError(t, result.Error)
			assert.Equal(t, tt.wantObserved, result.RunOnceObserved)
			if tt.wantObserved {
				assert.Equal(t, &runOnceAt, repo.Status.ObservedRunOnceAt)
			} else {
				assert.Nil(t, repo.Status.ObservedRunOnceAt)
			}
		})
	}
}
