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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/event"

	configapi "github.com/kptdev/porch/api/porchconfig/v1alpha1"
	cachetypes "github.com/kptdev/porch/test/mockery/mocks/porch/pkg/cache/types"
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
		wantFull   bool
	}{
		{name: "annotation added", annotation: enabled, observed: ptr.To(false), wantFull: true},
		{name: "annotation removed", observed: ptr.To(true), wantFull: true},
		{name: "annotated and recorded", annotation: enabled, observed: ptr.To(true)},
		{name: "not annotated and recorded", observed: ptr.To(false)},
		{name: "not recorded yet", annotation: enabled},
		{name: "annotation added before a restart", annotation: enabled, observed: ptr.To(false), coldStart: true, wantFull: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := syncedRepo(tt.annotation, tt.observed)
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
