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
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	porchv1alpha2 "github.com/kptdev/porch/api/porch/v1alpha2"
	api "github.com/kptdev/porch/api/porchconfig/v1alpha1"
	configtypes "github.com/kptdev/porch/config/types"
	"github.com/kptdev/porch/pkg/repository"
	mockclient "github.com/kptdev/porch/test/mockery/mocks/external/sigs.k8s.io/controller-runtime/pkg/client"
	cachetypes "github.com/kptdev/porch/test/mockery/mocks/porch/pkg/cache/types"
	mockRepo "github.com/kptdev/porch/test/mockery/mocks/porch/pkg/repository"
)

func TestIsSyncInProgress(t *testing.T) {
	now := time.Now()
	tests := []struct {
		name     string
		repo     *api.Repository
		expected bool
	}{
		{
			name: "sync in progress",
			repo: &api.Repository{
				Status: api.RepositoryStatus{
					Conditions: []metav1.Condition{{
						Type:               api.RepositoryReady,
						Status:             metav1.ConditionFalse,
						Reason:             api.ReasonReconciling,
						LastTransitionTime: metav1.NewTime(now.Add(-5 * time.Minute)),
					}},
				},
			},
			expected: true,
		},
		{
			name: "sync stale - over 20 minutes",
			repo: &api.Repository{
				ObjectMeta: metav1.ObjectMeta{Name: "stale-repo"},
				Status: api.RepositoryStatus{
					Conditions: []metav1.Condition{{
						Type:               api.RepositoryReady,
						Status:             metav1.ConditionFalse,
						Reason:             api.ReasonReconciling,
						LastTransitionTime: metav1.NewTime(now.Add(-25 * time.Minute)),
					}},
				},
			},
			expected: false, // Stale sync is treated as not in progress
		},
		{
			name: "sync not in progress - ready",
			repo: &api.Repository{
				Status: api.RepositoryStatus{
					Conditions: []metav1.Condition{{
						Type:   api.RepositoryReady,
						Status: metav1.ConditionTrue,
					}},
				},
			},
			expected: false,
		},
		{
			name: "sync not in progress - failed",
			repo: &api.Repository{
				Status: api.RepositoryStatus{
					Conditions: []metav1.Condition{{
						Type:   api.RepositoryReady,
						Status: metav1.ConditionFalse,
						Reason: "Failed",
					}},
				},
			},
			expected: false,
		},
		{
			name: "no conditions",
			repo: &api.Repository{
				Status: api.RepositoryStatus{},
			},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &RepositoryReconciler{}
			result := r.isSyncInProgress(context.Background(), tt.repo)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestCalculateNextSyncInterval(t *testing.T) {
	now := time.Now()
	tests := []struct {
		name     string
		repo     *api.Repository
		expected time.Duration
	}{
		{
			name: "returns health check interval when sooner",
			repo: &api.Repository{
				Status: api.RepositoryStatus{
					Conditions: []metav1.Condition{{
						Type:               api.RepositoryReady,
						Status:             metav1.ConditionTrue,
						LastTransitionTime: metav1.NewTime(now.Add(-2 * time.Minute)),
					}},
				},
			},
			expected: 3 * time.Minute, // 5m health check - 2m elapsed
		},
		{
			name: "returns full sync interval when sooner",
			repo: &api.Repository{
				Status: api.RepositoryStatus{
					LastFullSyncTime: &metav1.Time{Time: now.Add(-55 * time.Minute)},
					Conditions: []metav1.Condition{{
						Type:               api.RepositoryReady,
						Status:             metav1.ConditionTrue,
						LastTransitionTime: metav1.NewTime(now.Add(-1 * time.Minute)),
					}},
				},
			},
			expected: 4 * time.Minute, // Health check in 4m, full sync in 5m
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &RepositoryReconciler{
				Cfg: configtypes.RepositoryController{
					HealthCheckFrequency: configtypes.DurationFrom(5 * time.Minute),
					FullSyncFrequency:    configtypes.DurationFrom(1 * time.Hour),
				},
			}
			result := r.calculateNextSyncInterval(tt.repo)
			assert.InDelta(t, tt.expected.Seconds(), result.Seconds(), 2.0)
		})
	}
}

func TestIsFullSyncDue(t *testing.T) {
	now := time.Now()
	tests := []struct {
		name     string
		repo     *api.Repository
		expected bool
	}{
		{
			name: "never synced - no annotation",
			repo: &api.Repository{
				Status: api.RepositoryStatus{},
			},
			expected: true,
		},
		{
			name: "full sync due - old sync time",
			repo: &api.Repository{
				Status: api.RepositoryStatus{
					LastFullSyncTime: &metav1.Time{Time: now.Add(-2 * time.Hour)},
				},
			},
			expected: true,
		},
		{
			name: "full sync not due - recent sync",
			repo: &api.Repository{
				Status: api.RepositoryStatus{
					LastFullSyncTime: &metav1.Time{Time: now.Add(-30 * time.Minute)},
				},
			},
			expected: false,
		},
		{
			name: "blocked by error condition",
			repo: &api.Repository{
				Status: api.RepositoryStatus{
					LastFullSyncTime: &metav1.Time{Time: now.Add(-2 * time.Hour)},
					Conditions: []metav1.Condition{{
						Type:   api.RepositoryReady,
						Status: metav1.ConditionFalse,
						Reason: api.ReasonError,
					}},
				},
			},
			expected: false,
		},
		{
			name: "blocked by pending RunOnceAt",
			repo: &api.Repository{
				Spec: api.RepositorySpec{
					Sync: &api.RepositorySync{
						RunOnceAt: &metav1.Time{Time: now.Add(time.Hour)},
					},
				},
				Status: api.RepositoryStatus{
					LastFullSyncTime: &metav1.Time{Time: now.Add(-2 * time.Hour)},
				},
			},
			expected: false,
		},
		{
			name: "custom schedule - sync due",
			repo: &api.Repository{
				Spec: api.RepositorySpec{
					Sync: &api.RepositorySync{
						Schedule: "*/1 * * * *", // Every minute
					},
				},
				Status: api.RepositoryStatus{
					LastFullSyncTime: &metav1.Time{Time: now.Add(-2 * time.Minute)},
				},
			},
			expected: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &RepositoryReconciler{
				Cfg: configtypes.RepositoryController{
					FullSyncFrequency: configtypes.DurationFrom(1 * time.Hour),
				},
			}
			result := r.isFullSyncDue(tt.repo)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestIsOneTimeSyncDue(t *testing.T) {
	now := time.Now()
	tests := []struct {
		name     string
		repo     *api.Repository
		expected bool
	}{
		{
			name: "one-time sync due",
			repo: &api.Repository{
				Spec: api.RepositorySpec{
					Sync: &api.RepositorySync{
						RunOnceAt: &metav1.Time{Time: now.Add(-time.Hour)},
					},
				},
			},
			expected: true,
		},
		{
			name: "one-time sync not due",
			repo: &api.Repository{
				Spec: api.RepositorySpec{
					Sync: &api.RepositorySync{
						RunOnceAt: &metav1.Time{Time: now.Add(time.Hour)},
					},
				},
			},
			expected: false,
		},
		{
			name: "no one-time sync",
			repo: &api.Repository{
				Spec: api.RepositorySpec{
					Sync: &api.RepositorySync{},
				},
			},
			expected: false,
		},
		{
			name: "nil sync spec",
			repo: &api.Repository{
				Spec: api.RepositorySpec{
					Sync: nil,
				},
			},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &RepositoryReconciler{}
			result := r.isOneTimeSyncDue(tt.repo)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestDetermineRetryInterval(t *testing.T) {
	tests := []struct {
		name     string
		err      error
		expected time.Duration
	}{
		{
			name:     "network error - no such host",
			err:      errors.New("no such host"),
			expected: 30 * time.Second,
		},
		{
			name:     "network error - connection refused",
			err:      errors.New("connection refused"),
			expected: 30 * time.Second,
		},
		{
			name:     "auth error - authentication",
			err:      errors.New("authentication failed"),
			expected: 10 * time.Minute,
		},
		{
			name:     "auth error - permission denied",
			err:      errors.New("permission denied"),
			expected: 10 * time.Minute,
		},
		{
			name:     "auth error - failed to resolve credentials",
			err:      errors.New("failed to resolve credentials"),
			expected: 10 * time.Minute,
		},
		{
			name:     "auth error - resolved credentials are invalid",
			err:      errors.New("resolved credentials are invalid"),
			expected: 10 * time.Minute,
		},
		{
			name:     "repo error - not found",
			err:      errors.New("repository not found"),
			expected: 2 * time.Minute,
		},
		{
			name:     "repo error - invalid",
			err:      errors.New("invalid repository"),
			expected: 2 * time.Minute,
		},
		{
			name:     "repo error - branch",
			err:      errors.New("branch not found"),
			expected: 2 * time.Minute,
		},
		{
			name:     "timeout error",
			err:      errors.New("timeout occurred"),
			expected: 1 * time.Minute,
		},
		{
			name:     "deadline error",
			err:      errors.New("deadline exceeded"),
			expected: 1 * time.Minute,
		},
		{
			name:     "tls error - certificate",
			err:      errors.New("certificate error"),
			expected: 5 * time.Minute,
		},
		{
			name:     "tls error - tls",
			err:      errors.New("tls handshake failed"),
			expected: 5 * time.Minute,
		},
		{
			name:     "tls error - ssl",
			err:      errors.New("ssl error"),
			expected: 5 * time.Minute,
		},
		{
			name:     "rate limit error",
			err:      errors.New("rate limit exceeded"),
			expected: 5 * time.Minute,
		},
		{
			name:     "rate limit error - too many requests",
			err:      errors.New("too many requests"),
			expected: 5 * time.Minute,
		},
		{
			name:     "unknown error",
			err:      errors.New("unknown error"),
			expected: 30 * time.Second, // Default retry interval
		},
		{
			// Matches on the error, not its text, so a wrapped message that contains
			// words such as "invalid" or "not found" still gets the long interval.
			name:     "v1alpha2 not configured, wrapped",
			err:      fmt.Errorf("%w: cache type invalid, not found", errV1Alpha2Unavailable),
			expected: 10 * time.Minute,
		},
		{
			name:     "case insensitive matching",
			err:      errors.New("NO SUCH HOST"),
			expected: 30 * time.Second,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &RepositoryReconciler{}
			result := r.determineRetryInterval(tt.err)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestClearOneTimeSyncFlag(t *testing.T) {
	ctx := context.Background()
	now := metav1.Now()

	tests := []struct {
		name          string
		repo          *api.Repository
		patchError    error
		expectedError string
	}{
		{
			name: "clears one-time sync flag",
			repo: &api.Repository{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-repo",
					Namespace: "test-ns",
				},
				Spec: api.RepositorySpec{
					Sync: &api.RepositorySync{
						RunOnceAt: &now,
					},
				},
			},
		},
		{
			name: "no one-time sync flag",
			repo: &api.Repository{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-repo",
					Namespace: "test-ns",
				},
				Spec: api.RepositorySpec{
					Sync: &api.RepositorySync{},
				},
			},
		},
		{
			name: "nil sync spec",
			repo: &api.Repository{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-repo",
					Namespace: "test-ns",
				},
				Spec: api.RepositorySpec{
					Sync: nil,
				},
			},
		},
		{
			name: "patch fails",
			repo: &api.Repository{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-repo",
					Namespace: "test-ns",
				},
				Spec: api.RepositorySpec{
					Sync: &api.RepositorySync{
						RunOnceAt: &now,
					},
				},
			},
			patchError:    errors.New("patch failed"),
			expectedError: "patch failed",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockClient := mockclient.NewMockClient(t)

			if tt.repo.Spec.Sync != nil && tt.repo.Spec.Sync.RunOnceAt != nil {
				mockClient.EXPECT().Patch(ctx, mock.Anything, mock.Anything).Return(tt.patchError)
			}

			r := &RepositoryReconciler{
				Client: mockClient,
			}

			err := r.clearOneTimeSyncFlag(ctx, tt.repo)

			if tt.expectedError != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectedError)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestSyncRepository(t *testing.T) {
	ctx := context.Background()
	repo := &api.Repository{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-repo",
			Namespace: "test-ns",
		},
	}

	tests := []struct {
		name              string
		openError         error
		connectivityError error
		historyError      error
		refreshError      error
		listError         error
		expectedError     string
	}{
		{
			name: "successful sync",
		},
		{
			name:          "open repository fails",
			openError:     errors.New("failed to open repository"),
			expectedError: "failed to open",
		},
		{
			name:              "connectivity check fails",
			connectivityError: errors.New("branch \"main\" not found in repository"),
			expectedError:     "not found",
		},
		{
			name:          "history validation fails",
			historyError:  errors.New("repository hash \"abc\" registered on the repository is not present in the history"),
			expectedError: "not present in the history",
		},
		{
			name:          "refresh fails",
			refreshError:  errors.New("refresh failed"),
			expectedError: "refresh",
		},
		{
			name:          "list packages fails",
			listError:     errors.New("list failed"),
			expectedError: "list",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockCache := cachetypes.NewMockCache(t)
			mockRepository := mockRepo.NewMockRepository(t)

			// New order: connectivity -> history -> open -> refresh -> list.
			// The history/connectivity checks must run BEFORE OpenRepository so a
			// rehome to an unrelated remote is rejected before opening can create
			// and push a branch. mockery fails the test if OpenRepository is called
			// when it was not EXPECTed, so leaving it unset on the connectivity/
			// history failure cases asserts "rejected histories never open".
			if tt.connectivityError != nil {
				mockCache.EXPECT().CheckRepositoryConnectivity(ctx, repo).Return(tt.connectivityError)
			} else {
				mockCache.EXPECT().CheckRepositoryConnectivity(ctx, repo).Return(nil)

				if tt.historyError != nil {
					mockCache.EXPECT().ValidateRepositoryHistory(ctx, repo).Return(tt.historyError)
				} else {
					mockCache.EXPECT().ValidateRepositoryHistory(ctx, repo).Return(nil)

					if tt.openError != nil {
						mockCache.EXPECT().OpenRepository(ctx, repo).Return(nil, tt.openError)
					} else {
						mockCache.EXPECT().OpenRepository(ctx, repo).Return(mockRepository, nil)

						if tt.refreshError != nil {
							mockRepository.EXPECT().Refresh(ctx).Return(tt.refreshError)
						} else {
							mockRepository.EXPECT().Refresh(ctx).Return(nil)

							if tt.listError != nil {
								mockRepository.EXPECT().ListPackageRevisions(ctx, mock.Anything).Return(nil, tt.listError)
							} else {
								mockRepository.EXPECT().ListPackageRevisions(ctx, mock.Anything).Return(nil, nil)
								mockRepository.EXPECT().BranchCommitHash(ctx).Return("abc123", nil)
							}
						}
					}
				}
			}

			r := &RepositoryReconciler{
				Cache: mockCache,
			}

			_, _, _, err := r.syncRepository(ctx, repo)

			if tt.expectedError != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectedError)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestIsHealthCheckDue(t *testing.T) {
	now := time.Now()
	tests := []struct {
		name     string
		repo     *api.Repository
		expected bool
	}{
		{
			name: "never checked",
			repo: &api.Repository{
				Status: api.RepositoryStatus{},
			},
			expected: true,
		},
		{
			name: "health check due",
			repo: &api.Repository{
				Status: api.RepositoryStatus{
					Conditions: []metav1.Condition{{
						Type:               api.RepositoryReady,
						Status:             metav1.ConditionTrue,
						LastTransitionTime: metav1.NewTime(now.Add(-6 * time.Minute)),
					}},
				},
			},
			expected: true,
		},
		{
			name: "health check not due",
			repo: &api.Repository{
				Status: api.RepositoryStatus{
					Conditions: []metav1.Condition{{
						Type:               api.RepositoryReady,
						Status:             metav1.ConditionTrue,
						LastTransitionTime: metav1.NewTime(now.Add(-2 * time.Minute)),
					}},
				},
			},
			expected: false,
		},
		{
			name: "blocked by error condition",
			repo: &api.Repository{
				Status: api.RepositoryStatus{
					Conditions: []metav1.Condition{{
						Type:               api.RepositoryReady,
						Status:             metav1.ConditionFalse,
						Reason:             api.ReasonError,
						LastTransitionTime: metav1.NewTime(now.Add(-10 * time.Minute)),
					}},
				},
			},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &RepositoryReconciler{
				Cfg: configtypes.RepositoryController{
					HealthCheckFrequency: configtypes.DurationFrom(5 * time.Minute),
				},
			}
			result := r.isHealthCheckDue(tt.repo)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestGetLastFullSyncTime(t *testing.T) {
	now := time.Now()
	tests := []struct {
		name     string
		repo     *api.Repository
		expected time.Time
	}{
		{
			name: "has LastFullSyncTime",
			repo: &api.Repository{
				Status: api.RepositoryStatus{
					LastFullSyncTime: &metav1.Time{Time: now},
				},
			},
			expected: now,
		},
		{
			name: "no LastFullSyncTime",
			repo: &api.Repository{
				Status: api.RepositoryStatus{},
			},
			expected: time.Time{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &RepositoryReconciler{}
			result := r.getLastFullSyncTime(tt.repo)
			assert.Equal(t, tt.expected.Unix(), result.Unix())
		})
	}
}

func TestGetLastStatusUpdateTime(t *testing.T) {
	now := time.Now()
	tests := []struct {
		name     string
		repo     *api.Repository
		expected time.Time
	}{
		{
			name: "has ready condition",
			repo: &api.Repository{
				Status: api.RepositoryStatus{
					Conditions: []metav1.Condition{{
						Type:               api.RepositoryReady,
						Status:             metav1.ConditionTrue,
						LastTransitionTime: metav1.NewTime(now),
					}},
				},
			},
			expected: now,
		},
		{
			name: "has ready condition false",
			repo: &api.Repository{
				Status: api.RepositoryStatus{
					Conditions: []metav1.Condition{{
						Type:               api.RepositoryReady,
						Status:             metav1.ConditionFalse,
						LastTransitionTime: metav1.NewTime(now),
					}},
				},
			},
			expected: now,
		},
		{
			name: "no conditions",
			repo: &api.Repository{
				Status: api.RepositoryStatus{},
			},
			expected: time.Time{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &RepositoryReconciler{}
			result := r.getLastStatusUpdateTime(tt.repo)
			assert.Equal(t, tt.expected.Unix(), result.Unix())
		})
	}
}

func TestDetermineSyncDecision(t *testing.T) {
	now := time.Now()
	ctx := context.Background()

	tests := []struct {
		name         string
		repo         *api.Repository
		expectedType OperationType
		expectedNeed bool
	}{
		{
			name: "sync in progress",
			repo: &api.Repository{
				Status: api.RepositoryStatus{
					Conditions: []metav1.Condition{{
						Type:               api.RepositoryReady,
						Status:             metav1.ConditionFalse,
						Reason:             api.ReasonReconciling,
						LastTransitionTime: metav1.NewTime(now.Add(-5 * time.Minute)),
					}},
				},
			},
			expectedType: OperationHealthCheck,
			expectedNeed: false,
		},
		{
			name: "RunOnceAt due",
			repo: &api.Repository{
				Spec: api.RepositorySpec{
					Sync: &api.RepositorySync{
						RunOnceAt: &metav1.Time{Time: now.Add(-time.Hour)},
					},
				},
			},
			expectedType: OperationFullSync,
			expectedNeed: true,
		},
		{
			name: "spec changed",
			repo: &api.Repository{
				ObjectMeta: metav1.ObjectMeta{
					Generation: 2,
				},
				Status: api.RepositoryStatus{
					ObservedGeneration: 1,
					Conditions: []metav1.Condition{{
						Type:   api.RepositoryReady,
						Status: metav1.ConditionTrue,
					}},
				},
			},
			expectedType: OperationFullSync,
			expectedNeed: true,
		},
		{
			name: "error retry due",
			repo: &api.Repository{
				Status: api.RepositoryStatus{
					Conditions: []metav1.Condition{{
						Type:               api.RepositoryReady,
						Status:             metav1.ConditionFalse,
						Reason:             api.ReasonError,
						Message:            "error",
						LastTransitionTime: metav1.NewTime(now.Add(-10 * time.Minute)),
					}},
				},
			},
			expectedType: OperationHealthCheck,
			expectedNeed: true,
		},
		{
			name: "full sync due",
			repo: &api.Repository{
				Status: api.RepositoryStatus{
					LastFullSyncTime: &metav1.Time{Time: now.Add(-2 * time.Hour)},
					Conditions: []metav1.Condition{{
						Type:               api.RepositoryReady,
						Status:             metav1.ConditionTrue,
						LastTransitionTime: metav1.NewTime(now.Add(-2 * time.Minute)),
					}},
				},
			},
			expectedType: OperationFullSync,
			expectedNeed: true,
		},
		{
			name: "health check due",
			repo: &api.Repository{
				Status: api.RepositoryStatus{
					LastFullSyncTime: &metav1.Time{Time: now.Add(-30 * time.Minute)},
					Conditions: []metav1.Condition{{
						Type:               api.RepositoryReady,
						Status:             metav1.ConditionTrue,
						LastTransitionTime: metav1.NewTime(now.Add(-6 * time.Minute)),
					}},
				},
			},
			expectedType: OperationHealthCheck,
			expectedNeed: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &RepositoryReconciler{
				Cfg: configtypes.RepositoryController{
					HealthCheckFrequency: configtypes.DurationFrom(5 * time.Minute),
					FullSyncFrequency:    configtypes.DurationFrom(1 * time.Hour),
				},
			}
			r.coldStartRepos.Store(tt.repo.Namespace+"/"+tt.repo.Name, true)
			decision := r.determineSyncDecision(ctx, tt.repo)
			assert.Equal(t, tt.expectedType, decision.Type)
			assert.Equal(t, tt.expectedNeed, decision.SyncNecessary)
		})
	}
}

// TestDetermineSyncDecisionColdStart verifies that on the first reconcile after a
// restart (repo not yet in coldStartRepos), the decision is OperationOpenOnly —
// load the repo into the cache without forcing a full git sync. This is the fix
// for the thundering-herd full re-sync of every repo on restart; a full sync
// would instead flip every repo Ready=False and saturate the sync limiter.
func TestDetermineSyncDecisionColdStart(t *testing.T) {
	now := time.Now()
	ctx := context.Background()

	// A repo that was synced recently by the previous pod and is currently Ready.
	// A forced cold-start full sync is unnecessary here; open-only is correct.
	repo := &api.Repository{
		ObjectMeta: metav1.ObjectMeta{Name: "repo-cold", Namespace: "ns"},
		Status: api.RepositoryStatus{
			LastFullSyncTime: &metav1.Time{Time: now.Add(-5 * time.Minute)},
			Conditions: []metav1.Condition{{
				Type:               api.RepositoryReady,
				Status:             metav1.ConditionTrue,
				LastTransitionTime: metav1.NewTime(now.Add(-5 * time.Minute)),
			}},
		},
	}

	r := &RepositoryReconciler{
		Cfg: configtypes.RepositoryController{
			HealthCheckFrequency: configtypes.DurationFrom(5 * time.Minute),
			FullSyncFrequency:    configtypes.DurationFrom(1 * time.Hour),
		},
	}

	// First reconcile (cold start): coldStartRepos is empty → open-only, not full sync.
	decision := r.determineSyncDecision(ctx, repo)
	assert.Equal(t, OperationOpenOnly, decision.Type, "cold start must open-only, not force a full sync")
	assert.True(t, decision.SyncNecessary)

	// Simulate performOpenOnly marking the repo handled, then reconcile again:
	// it must fall through to the normal schedule. This repo was synced 5m ago
	// (< FullSyncFrequency), so no full sync is due — a health check at most.
	r.coldStartRepos.Store(repo.Namespace+"/"+repo.Name, true)
	decision = r.determineSyncDecision(ctx, repo)
	assert.NotEqual(t, OperationOpenOnly, decision.Type, "after cold start, use the normal schedule")
	assert.NotEqual(t, OperationFullSync, decision.Type, "recently-synced repo must not full sync after cold start")
}

// TestDetermineSyncDecisionUpdatedRepoNotColdStart verifies that a
// previously-synced repo whose spec changed while the controller was down (or
// whose spec-change event lands on the first post-restart reconcile) does NOT get
// the open-only cold-start treatment — the pending update must be synced.
func TestDetermineSyncDecisionUpdatedRepoNotColdStart(t *testing.T) {
	ctx := context.Background()
	now := time.Now()

	// Previously synced (LastFullSyncTime set) but spec changed since last sync
	// (ObservedGeneration != Generation). coldStartRepos is empty (fresh process).
	repo := &api.Repository{
		ObjectMeta: metav1.ObjectMeta{Name: "repo-updated", Namespace: "ns", Generation: 5},
		Status: api.RepositoryStatus{
			LastFullSyncTime:   &metav1.Time{Time: now.Add(-10 * time.Minute)},
			ObservedGeneration: 4, // < Generation → spec changed
			Conditions: []metav1.Condition{{
				Type:               api.RepositoryReady,
				Status:             metav1.ConditionTrue,
				LastTransitionTime: metav1.NewTime(now.Add(-10 * time.Minute)),
			}},
		},
	}

	r := &RepositoryReconciler{
		Cfg: configtypes.RepositoryController{
			HealthCheckFrequency: configtypes.DurationFrom(5 * time.Minute),
			FullSyncFrequency:    configtypes.DurationFrom(1 * time.Hour),
		},
	}

	decision := r.determineSyncDecision(ctx, repo)
	assert.NotEqual(t, OperationOpenOnly, decision.Type,
		"a repo with a pending spec change must not be treated as cold start")
	assert.Equal(t, OperationFullSync, decision.Type,
		"a spec-changed repo must full sync even on the first post-restart reconcile")
}

// TestDetermineSyncDecisionRunOnceAtForcesFullSyncOnColdStart verifies the
// force-sync escape hatch: setting spec.sync.runOnceAt (to now/past) forces a
// full sync even on the first post-restart reconcile, overriding the cold-start
// open-only optimization. This is how a user forces a fresh sync after a restart.
func TestDetermineSyncDecisionRunOnceAtForcesFullSyncOnColdStart(t *testing.T) {
	ctx := context.Background()
	now := time.Now()

	// Previously synced and clean, EXCEPT a runOnceAt was just requested (past
	// time, not yet observed). coldStartRepos is empty (fresh process).
	repo := &api.Repository{
		ObjectMeta: metav1.ObjectMeta{Name: "repo-forced", Namespace: "ns", Generation: 3},
		Spec: api.RepositorySpec{
			Sync: &api.RepositorySync{RunOnceAt: &metav1.Time{Time: now.Add(-1 * time.Minute)}},
		},
		Status: api.RepositoryStatus{
			LastFullSyncTime:   &metav1.Time{Time: now.Add(-10 * time.Minute)},
			ObservedGeneration: 3, // spec not otherwise changed
			// ObservedRunOnceAt nil → the runOnceAt request has not been observed.
			Conditions: []metav1.Condition{{
				Type:               api.RepositoryReady,
				Status:             metav1.ConditionTrue,
				LastTransitionTime: metav1.NewTime(now.Add(-10 * time.Minute)),
			}},
		},
	}

	r := &RepositoryReconciler{
		Cfg: configtypes.RepositoryController{
			HealthCheckFrequency: configtypes.DurationFrom(5 * time.Minute),
			FullSyncFrequency:    configtypes.DurationFrom(1 * time.Hour),
		},
	}

	decision := r.determineSyncDecision(ctx, repo)
	assert.NotEqual(t, OperationOpenOnly, decision.Type,
		"a pending runOnceAt must override cold-start open-only")
	assert.Equal(t, OperationFullSync, decision.Type,
		"runOnceAt must force a full sync even on the first post-restart reconcile")
}

// TestDetermineSyncDecisionNewRepoNotColdStart verifies that a brand-new repo
// (never completed a full sync, LastFullSyncTime == nil) does NOT get the
// open-only cold-start treatment — it must run its initial full sync so its
// packages load into the cache, otherwise clones/upstream lookups fail.
func TestDetermineSyncDecisionNewRepoNotColdStart(t *testing.T) {
	ctx := context.Background()

	// A freshly-registered repo: no LastFullSyncTime, not in coldStartRepos.
	repo := &api.Repository{
		ObjectMeta: metav1.ObjectMeta{Name: "repo-new", Namespace: "ns"},
		Status:     api.RepositoryStatus{},
	}

	r := &RepositoryReconciler{
		Cfg: configtypes.RepositoryController{
			HealthCheckFrequency: configtypes.DurationFrom(5 * time.Minute),
			FullSyncFrequency:    configtypes.DurationFrom(1 * time.Hour),
		},
	}

	decision := r.determineSyncDecision(ctx, repo)
	assert.NotEqual(t, OperationOpenOnly, decision.Type,
		"a never-synced repo must not be treated as cold start")
	assert.Equal(t, OperationFullSync, decision.Type,
		"a new repo must run its initial full sync to load packages")
}

func TestIsErrorRetryDue(t *testing.T) {
	now := time.Now()
	tests := []struct {
		name     string
		repo     *api.Repository
		expected bool
	}{
		{
			name: "retry time in message - due",
			repo: &api.Repository{
				Status: api.RepositoryStatus{
					Conditions: []metav1.Condition{{
						Type:               api.RepositoryReady,
						Status:             metav1.ConditionFalse,
						Reason:             api.ReasonError,
						Message:            "error",
						LastTransitionTime: metav1.NewTime(now.Add(-10 * time.Minute)),
					}},
				},
			},
			expected: true,
		},
		{
			name: "error message without retry time - due",
			repo: &api.Repository{
				Status: api.RepositoryStatus{
					Conditions: []metav1.Condition{{
						Type:               api.RepositoryReady,
						Status:             metav1.ConditionFalse,
						Reason:             api.ReasonError,
						Message:            "connection refused",
						LastTransitionTime: metav1.NewTime(now.Add(-time.Minute)),
					}},
				},
			},
			expected: true,
		},
		{
			name: "error message without retry time - not due",
			repo: &api.Repository{
				Status: api.RepositoryStatus{
					Conditions: []metav1.Condition{{
						Type:               api.RepositoryReady,
						Status:             metav1.ConditionFalse,
						Reason:             api.ReasonError,
						Message:            "connection refused",
						LastTransitionTime: metav1.NewTime(now.Add(-10 * time.Second)),
					}},
				},
			},
			expected: false,
		},
		{
			name: "no error condition",
			repo: &api.Repository{
				Status: api.RepositoryStatus{
					Conditions: []metav1.Condition{{
						Type:   api.RepositoryReady,
						Status: metav1.ConditionTrue,
					}},
				},
			},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &RepositoryReconciler{}
			result := r.isErrorRetryDue(tt.repo)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestGetRequeueInterval(t *testing.T) {
	now := time.Now()
	tests := []struct {
		name     string
		repo     *api.Repository
		expected time.Duration
	}{
		{
			name: "error with generic message",
			repo: &api.Repository{
				Status: api.RepositoryStatus{
					Conditions: []metav1.Condition{{
						Type:    api.RepositoryReady,
						Status:  metav1.ConditionFalse,
						Reason:  api.ReasonError,
						Message: "error",
					}},
				},
			},
			expected: 30 * time.Second,
		},
		{
			name: "error with message - no retry time",
			repo: &api.Repository{
				Status: api.RepositoryStatus{
					Conditions: []metav1.Condition{{
						Type:    api.RepositoryReady,
						Status:  metav1.ConditionFalse,
						Reason:  api.ReasonError,
						Message: "connection refused",
					}},
				},
			},
			expected: 30 * time.Second,
		},
		{
			name: "error with empty message",
			repo: &api.Repository{
				Status: api.RepositoryStatus{
					Conditions: []metav1.Condition{{
						Type:    api.RepositoryReady,
						Status:  metav1.ConditionFalse,
						Reason:  api.ReasonError,
						Message: "",
					}},
				},
			},
			expected: 30 * time.Second,
		},
		{
			name: "no error - calculate next sync",
			repo: &api.Repository{
				Status: api.RepositoryStatus{
					LastFullSyncTime: &metav1.Time{Time: now.Add(-30 * time.Minute)},
					Conditions: []metav1.Condition{{
						Type:               api.RepositoryReady,
						Status:             metav1.ConditionTrue,
						LastTransitionTime: metav1.NewTime(now.Add(-2 * time.Minute)),
					}},
				},
			},
			expected: 3 * time.Minute,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &RepositoryReconciler{
				Cfg: configtypes.RepositoryController{
					HealthCheckFrequency: configtypes.DurationFrom(5 * time.Minute),
					FullSyncFrequency:    configtypes.DurationFrom(1 * time.Hour),
				},
			}
			result := r.getRequeueInterval(tt.repo)
			assert.InDelta(t, tt.expected.Seconds(), result.Seconds(), 2.0)
		})
	}
}

func TestCalculateNextSyncIntervalExtended(t *testing.T) {
	now := time.Now()
	tests := []struct {
		name     string
		repo     *api.Repository
		expected time.Duration
	}{
		{
			name: "RunOnceAt in future",
			repo: &api.Repository{
				Spec: api.RepositorySpec{
					Sync: &api.RepositorySync{
						RunOnceAt: &metav1.Time{Time: now.Add(10 * time.Minute)},
					},
				},
			},
			expected: 10 * time.Minute,
		},
		{
			name: "RunOnceAt in past - no status",
			repo: &api.Repository{
				Spec: api.RepositorySpec{
					Sync: &api.RepositorySync{
						RunOnceAt: &metav1.Time{Time: now.Add(-time.Hour)},
					},
				},
			},
			// When no status exists, use health check frequency to avoid tight loops
			// In production, determineSyncDecision would detect this as "sync needed" and never call this function
			expected: 5 * time.Minute,
		},
		{
			name: "custom schedule - next sync in future",
			repo: &api.Repository{
				Spec: api.RepositorySpec{
					Sync: &api.RepositorySync{
						Schedule: "0 0 * * *", // Daily at midnight
					},
				},
				Status: api.RepositoryStatus{
					LastFullSyncTime: &metav1.Time{Time: time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)},
					Conditions: []metav1.Condition{{
						Type:               api.RepositoryReady,
						Status:             metav1.ConditionTrue,
						LastTransitionTime: metav1.NewTime(time.Date(2024, 1, 1, 10, 28, 0, 0, time.UTC)),
					}},
				},
			},
			// Health check is sooner than next cron run
			expected: 0, // Will be between 0 and 5 minutes
		},
		{
			name: "invalid schedule - fallback to default",
			repo: &api.Repository{
				Spec: api.RepositorySpec{
					Sync: &api.RepositorySync{
						Schedule: "invalid",
					},
				},
				Status: api.RepositoryStatus{
					LastFullSyncTime: &metav1.Time{Time: now.Add(-30 * time.Minute)},
					Conditions: []metav1.Condition{{
						Type:               api.RepositoryReady,
						Status:             metav1.ConditionTrue,
						LastTransitionTime: metav1.NewTime(now.Add(-2 * time.Minute)),
					}},
				},
			},
			expected: 3 * time.Minute,
		},
		{
			name: "no last sync time with schedule",
			repo: &api.Repository{
				Spec: api.RepositorySpec{
					Sync: &api.RepositorySync{
						Schedule: "0 * * * *", // Every hour at :00
					},
				},
				Status: api.RepositoryStatus{
					// No LastFullSyncTime - will use time.Now() as baseline
					Conditions: []metav1.Condition{{
						Type:               api.RepositoryReady,
						Status:             metav1.ConditionTrue,
						LastTransitionTime: metav1.NewTime(time.Date(2024, 1, 1, 10, 28, 0, 0, time.UTC)),
					}},
				},
			},
			expected: 0, // Will be between 0 and 5 minutes
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &RepositoryReconciler{
				Cfg: configtypes.RepositoryController{
					HealthCheckFrequency: configtypes.DurationFrom(5 * time.Minute),
					FullSyncFrequency:    configtypes.DurationFrom(1 * time.Hour),
				},
			}
			result := r.calculateNextSyncInterval(tt.repo)
			if tt.expected == 0 {
				assert.True(t, result >= 0 && result <= 5*time.Minute, "expected 0-5 minutes, got %v", result)
			} else {
				assert.InDelta(t, tt.expected.Seconds(), result.Seconds(), 2.0)
			}
		})
	}
}

func TestDetermineSyncDecisionExtended(t *testing.T) {
	now := time.Now()
	ctx := context.Background()

	tests := []struct {
		name         string
		repo         *api.Repository
		expectedType OperationType
		expectedNeed bool
	}{
		{
			name: "spec changed with future RunOnceAt",
			repo: &api.Repository{
				ObjectMeta: metav1.ObjectMeta{
					Generation: 2,
				},
				Spec: api.RepositorySpec{
					Sync: &api.RepositorySync{
						RunOnceAt: &metav1.Time{Time: now.Add(time.Hour)},
					},
				},
				Status: api.RepositoryStatus{
					ObservedGeneration: 1,
					Conditions: []metav1.Condition{{
						Type:   api.RepositoryReady,
						Status: metav1.ConditionTrue,
					}},
				},
			},
			expectedType: OperationHealthCheck,
			expectedNeed: false,
		},
		{
			name: "nothing needed",
			repo: &api.Repository{
				Status: api.RepositoryStatus{
					LastFullSyncTime: &metav1.Time{Time: now.Add(-30 * time.Minute)},
					Conditions: []metav1.Condition{{
						Type:               api.RepositoryReady,
						Status:             metav1.ConditionTrue,
						LastTransitionTime: metav1.NewTime(now.Add(-2 * time.Minute)),
					}},
				},
			},
			expectedType: OperationHealthCheck,
			expectedNeed: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &RepositoryReconciler{
				Cfg: configtypes.RepositoryController{
					HealthCheckFrequency: configtypes.DurationFrom(5 * time.Minute),
					FullSyncFrequency:    configtypes.DurationFrom(1 * time.Hour),
				},
			}
			r.coldStartRepos.Store(tt.repo.Namespace+"/"+tt.repo.Name, true)
			decision := r.determineSyncDecision(ctx, tt.repo)
			assert.Equal(t, tt.expectedType, decision.Type)
			assert.Equal(t, tt.expectedNeed, decision.SyncNecessary)
		})
	}
}

func TestIsFullSyncDue_CronScheduleEdgeCases(t *testing.T) {
	// Use a fixed time to avoid flakiness from minute boundaries
	// Set to 10:02:30 - safely in the middle of a 5-minute interval
	now := time.Date(2024, 1, 1, 10, 2, 30, 0, time.UTC)
	tests := []struct {
		name     string
		repo     *api.Repository
		expected bool
	}{
		{
			name: "cron faster than frequency - cron due",
			repo: &api.Repository{
				Spec: api.RepositorySpec{
					Sync: &api.RepositorySync{
						Schedule: "*/5 * * * *", // Every 5 minutes
					},
				},
				Status: api.RepositoryStatus{
					LastFullSyncTime: &metav1.Time{Time: now.Add(-6 * time.Minute)},
				},
			},
			expected: true, // Cron overrides frequency
		},
		{
			name: "invalid cron - fallback to frequency - due",
			repo: &api.Repository{
				Spec: api.RepositorySpec{
					Sync: &api.RepositorySync{
						Schedule: "invalid cron",
					},
				},
				Status: api.RepositoryStatus{
					LastFullSyncTime: &metav1.Time{Time: now.Add(-2 * time.Hour)},
				},
			},
			expected: true, // Falls back to frequency
		},
		{
			name: "no cron - uses frequency - due",
			repo: &api.Repository{
				Status: api.RepositoryStatus{
					LastFullSyncTime: &metav1.Time{Time: now.Add(-2 * time.Hour)},
				},
			},
			expected: true, // Uses default frequency
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &RepositoryReconciler{
				Cfg: configtypes.RepositoryController{
					FullSyncFrequency: configtypes.DurationFrom(1 * time.Hour),
				},
			}
			result := r.isFullSyncDue(tt.repo)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestDetermineSyncDecision_RunOnceAtInteractions(t *testing.T) {
	now := time.Now()
	ctx := context.Background()

	tests := []struct {
		name         string
		repo         *api.Repository
		expectedType OperationType
		expectedNeed bool
	}{
		{
			name: "RunOnceAt due + cron not due - RunOnceAt wins",
			repo: &api.Repository{
				Spec: api.RepositorySpec{
					Sync: &api.RepositorySync{
						RunOnceAt: &metav1.Time{Time: now.Add(-time.Minute)}, // Due
						Schedule:  "0 */6 * * *",                             // Not due for hours
					},
				},
				Status: api.RepositoryStatus{
					LastFullSyncTime: &metav1.Time{Time: now.Add(-2 * time.Minute)},
					Conditions: []metav1.Condition{{
						Type:               api.RepositoryReady,
						Status:             metav1.ConditionTrue,
						LastTransitionTime: metav1.NewTime(now.Add(-2 * time.Minute)),
					}},
				},
			},
			expectedType: OperationFullSync,
			expectedNeed: true,
		},
		{
			name: "RunOnceAt future + cron due - waits for RunOnceAt",
			repo: &api.Repository{
				ObjectMeta: metav1.ObjectMeta{
					Generation: 2,
				},
				Spec: api.RepositorySpec{
					Sync: &api.RepositorySync{
						RunOnceAt: &metav1.Time{Time: now.Add(time.Hour)}, // Future
						Schedule:  "*/1 * * * *",                          // Due now
					},
				},
				Status: api.RepositoryStatus{
					ObservedGeneration: 1,
					LastFullSyncTime:   &metav1.Time{Time: now.Add(-2 * time.Hour)},
					Conditions: []metav1.Condition{{
						Type:               api.RepositoryReady,
						Status:             metav1.ConditionTrue,
						LastTransitionTime: metav1.NewTime(now.Add(-2 * time.Hour)),
					}},
				},
			},
			expectedType: OperationHealthCheck,
			expectedNeed: false, // Waits for RunOnceAt despite spec change
		},
		{
			name: "RunOnceAt due + spec changed - RunOnceAt wins",
			repo: &api.Repository{
				ObjectMeta: metav1.ObjectMeta{
					Generation: 2,
				},
				Spec: api.RepositorySpec{
					Sync: &api.RepositorySync{
						RunOnceAt: &metav1.Time{Time: now.Add(-time.Minute)},
					},
				},
				Status: api.RepositoryStatus{
					ObservedGeneration: 1,
					Conditions: []metav1.Condition{{
						Type:   api.RepositoryReady,
						Status: metav1.ConditionTrue,
					}},
				},
			},
			expectedType: OperationFullSync,
			expectedNeed: true,
		},
		{
			name: "RunOnceAt not due + spec changed - waits",
			repo: &api.Repository{
				ObjectMeta: metav1.ObjectMeta{
					Generation: 2,
				},
				Spec: api.RepositorySpec{
					Sync: &api.RepositorySync{
						RunOnceAt: &metav1.Time{Time: now.Add(10 * time.Minute)},
					},
				},
				Status: api.RepositoryStatus{
					ObservedGeneration: 1,
					Conditions: []metav1.Condition{{
						Type:   api.RepositoryReady,
						Status: metav1.ConditionTrue,
					}},
				},
			},
			expectedType: OperationHealthCheck,
			expectedNeed: false,
		},
		{
			name: "RunOnceAt not due + error retry due - waits for RunOnceAt",
			repo: &api.Repository{
				Spec: api.RepositorySpec{
					Sync: &api.RepositorySync{
						RunOnceAt: &metav1.Time{Time: now.Add(time.Hour)},
					},
				},
				Status: api.RepositoryStatus{
					Conditions: []metav1.Condition{{
						Type:               api.RepositoryReady,
						Status:             metav1.ConditionFalse,
						Reason:             api.ReasonError,
						Message:            "error",
						LastTransitionTime: metav1.NewTime(now.Add(-10 * time.Minute)),
					}},
				},
			},
			expectedType: OperationHealthCheck,
			expectedNeed: true, // Error retry does health check, not full sync
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &RepositoryReconciler{
				Cfg: configtypes.RepositoryController{
					HealthCheckFrequency: configtypes.DurationFrom(5 * time.Minute),
					FullSyncFrequency:    configtypes.DurationFrom(1 * time.Hour),
				},
			}
			r.coldStartRepos.Store(tt.repo.Namespace+"/"+tt.repo.Name, true)
			decision := r.determineSyncDecision(ctx, tt.repo)
			assert.Equal(t, tt.expectedType, decision.Type)
			assert.Equal(t, tt.expectedNeed, decision.SyncNecessary)
		})
	}
}

func TestGetSyncStaleTimeout(t *testing.T) {
	tests := []struct {
		name             string
		syncStaleTimeout time.Duration
		expected         time.Duration
	}{
		{
			name:             "custom timeout set",
			syncStaleTimeout: 30 * time.Minute,
			expected:         30 * time.Minute,
		},
		{
			name:             "default timeout",
			syncStaleTimeout: 0,
			expected:         20 * time.Minute,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &RepositoryReconciler{
				Cfg: configtypes.RepositoryController{
					SyncStaleTimeout: configtypes.DurationFrom(tt.syncStaleTimeout),
				},
			}
			result := r.getSyncStaleTimeout()
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestCalculateNextFullSyncTime(t *testing.T) {
	now := time.Now()
	tests := []struct {
		name     string
		repo     *api.Repository
		validate func(t *testing.T, result time.Time, now time.Time)
	}{
		{
			name: "with cron schedule and last sync",
			repo: &api.Repository{
				Spec: api.RepositorySpec{
					Sync: &api.RepositorySync{
						Schedule: "0 */1 * * *", // Every hour at :00
					},
				},
				Status: api.RepositoryStatus{
					LastFullSyncTime: &metav1.Time{Time: now.Add(-30 * time.Minute)},
				},
			},
			validate: func(t *testing.T, result time.Time, now time.Time) {
				// Just verify it returns a valid time (not zero)
				assert.False(t, result.IsZero(), "Should return a valid time")
			},
		},
		{
			name: "with invalid cron - uses default frequency",
			repo: &api.Repository{
				Spec: api.RepositorySpec{
					Sync: &api.RepositorySync{
						Schedule: "invalid",
					},
				},
			},
			validate: func(t *testing.T, result time.Time, now time.Time) {
				expected := now.Add(1 * time.Hour)
				assert.InDelta(t, expected.Unix(), result.Unix(), 2.0)
			},
		},
		{
			name: "no schedule - uses default frequency",
			repo: &api.Repository{
				Spec: api.RepositorySpec{},
			},
			validate: func(t *testing.T, result time.Time, now time.Time) {
				expected := now.Add(1 * time.Hour)
				assert.InDelta(t, expected.Unix(), result.Unix(), 2.0)
			},
		},
		{
			name: "cron with no last sync time",
			repo: &api.Repository{
				Spec: api.RepositorySpec{
					Sync: &api.RepositorySync{
						Schedule: "0 */1 * * *", // Every hour at :00
					},
				},
				Status: api.RepositoryStatus{},
			},
			validate: func(t *testing.T, result time.Time, now time.Time) {
				// Should be in the future
				assert.True(t, result.After(now), "Next sync should be in future")
				// Should be within 1 hour
				assert.True(t, result.Before(now.Add(61*time.Minute)), "Next sync should be within 61 minutes")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &RepositoryReconciler{
				Cfg: configtypes.RepositoryController{
					FullSyncFrequency: configtypes.DurationFrom(1 * time.Hour),
				},
			}
			result := r.calculateNextFullSyncTime(tt.repo)
			tt.validate(t, result, now)
		})
	}
}

func TestDetermineSyncDecision_PriorityOrder(t *testing.T) {
	now := time.Now()
	ctx := context.Background()

	tests := []struct {
		name         string
		repo         *api.Repository
		expectedType OperationType
		expectedNeed bool
		description  string
	}{
		{
			name: "priority 0: sync in progress blocks everything",
			repo: &api.Repository{
				ObjectMeta: metav1.ObjectMeta{
					Generation: 2,
				},
				Spec: api.RepositorySpec{
					Sync: &api.RepositorySync{
						RunOnceAt: &metav1.Time{Time: now.Add(-time.Minute)},
					},
				},
				Status: api.RepositoryStatus{
					ObservedGeneration: 1,
					LastFullSyncTime:   &metav1.Time{Time: now.Add(-2 * time.Hour)},
					Conditions: []metav1.Condition{{
						Type:               api.RepositoryReady,
						Status:             metav1.ConditionFalse,
						Reason:             api.ReasonReconciling,
						LastTransitionTime: metav1.NewTime(now.Add(-5 * time.Minute)),
					}},
				},
			},
			expectedType: OperationHealthCheck,
			expectedNeed: false,
			description:  "Sync in progress blocks RunOnceAt, spec change, and full sync",
		},
		{
			name: "priority 1: RunOnceAt beats spec change",
			repo: &api.Repository{
				ObjectMeta: metav1.ObjectMeta{
					Generation: 2,
				},
				Spec: api.RepositorySpec{
					Sync: &api.RepositorySync{
						RunOnceAt: &metav1.Time{Time: now.Add(-time.Minute)},
					},
				},
				Status: api.RepositoryStatus{
					ObservedGeneration: 1,
					Conditions: []metav1.Condition{{
						Type:   api.RepositoryReady,
						Status: metav1.ConditionTrue,
					}},
				},
			},
			expectedType: OperationFullSync,
			expectedNeed: true,
			description:  "RunOnceAt due takes priority over spec change",
		},
		{
			name: "priority 2: spec change beats error retry",
			repo: &api.Repository{
				ObjectMeta: metav1.ObjectMeta{
					Generation: 2,
				},
				Status: api.RepositoryStatus{
					ObservedGeneration: 1,
					Conditions: []metav1.Condition{{
						Type:               api.RepositoryReady,
						Status:             metav1.ConditionFalse,
						Reason:             api.ReasonError,
						Message:            "error",
						LastTransitionTime: metav1.NewTime(now.Add(-10 * time.Minute)),
					}},
				},
			},
			expectedType: OperationFullSync,
			expectedNeed: true,
			description:  "Spec change takes priority over error retry",
		},
		{
			name: "priority 3: error retry beats full sync",
			repo: &api.Repository{
				ObjectMeta: metav1.ObjectMeta{},
				Status: api.RepositoryStatus{
					LastFullSyncTime: &metav1.Time{Time: now.Add(-2 * time.Hour)},
					Conditions: []metav1.Condition{{
						Type:               api.RepositoryReady,
						Status:             metav1.ConditionFalse,
						Reason:             api.ReasonError,
						Message:            "connection refused",
						LastTransitionTime: metav1.NewTime(now.Add(-time.Minute)),
					}},
				},
			},
			expectedType: OperationHealthCheck,
			expectedNeed: true,
			description:  "Error retry takes priority over scheduled full sync",
		},
		{
			name: "priority 4: full sync beats health check",
			repo: &api.Repository{
				ObjectMeta: metav1.ObjectMeta{},
				Status: api.RepositoryStatus{
					LastFullSyncTime: &metav1.Time{Time: now.Add(-2 * time.Hour)},
					Conditions: []metav1.Condition{{
						Type:               api.RepositoryReady,
						Status:             metav1.ConditionTrue,
						LastTransitionTime: metav1.NewTime(now.Add(-10 * time.Minute)),
					}},
				},
			},
			expectedType: OperationFullSync,
			expectedNeed: true,
			description:  "Full sync takes priority over health check",
		},
		{
			name: "priority 5: health check when nothing else due",
			repo: &api.Repository{
				ObjectMeta: metav1.ObjectMeta{},
				Status: api.RepositoryStatus{
					LastFullSyncTime: &metav1.Time{Time: now.Add(-30 * time.Minute)},
					Conditions: []metav1.Condition{{
						Type:               api.RepositoryReady,
						Status:             metav1.ConditionTrue,
						LastTransitionTime: metav1.NewTime(now.Add(-6 * time.Minute)),
					}},
				},
			},
			expectedType: OperationHealthCheck,
			expectedNeed: true,
			description:  "Health check runs when nothing else is due",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &RepositoryReconciler{
				Cfg: configtypes.RepositoryController{
					HealthCheckFrequency: configtypes.DurationFrom(5 * time.Minute),
					FullSyncFrequency:    configtypes.DurationFrom(1 * time.Hour),
				},
			}
			r.coldStartRepos.Store(tt.repo.Namespace+"/"+tt.repo.Name, true)
			decision := r.determineSyncDecision(ctx, tt.repo)
			assert.Equal(t, tt.expectedType, decision.Type, tt.description)
			assert.Equal(t, tt.expectedNeed, decision.SyncNecessary, tt.description)
		})
	}
}

func TestInitializeSyncLimiter(t *testing.T) {
	tests := []struct {
		name               string
		maxConcurrentSyncs int
		expectedCapacity   int
	}{
		{
			name:               "uses custom value",
			maxConcurrentSyncs: 50,
			expectedCapacity:   50,
		},
		{
			name:               "uses default when zero",
			maxConcurrentSyncs: 0,
			expectedCapacity:   100,
		},
		{
			name:               "uses default when negative",
			maxConcurrentSyncs: -1,
			expectedCapacity:   100,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &RepositoryReconciler{
				Cfg: configtypes.RepositoryController{
					MaxConcurrentSyncs: tt.maxConcurrentSyncs,
				},
			}
			r.InitializeSyncLimiter()

			assert.Equal(t, tt.expectedCapacity, r.Cfg.MaxConcurrentSyncs)
			assert.Equal(t, tt.expectedCapacity, cap(r.syncLimiter))
		})
	}
}

// TestSyncRepositoryPkgRevSyncCondition verifies which PackageRevisionsSynced
// outcome a full sync produces for each repository/controller configuration.
func TestSyncRepositoryPkgRevSyncCondition(t *testing.T) {
	ctx := context.Background()
	allFilter := repository.ListPackageRevisionFilter{}

	tests := []struct {
		name               string
		annotated          bool
		createV1Alpha2     bool
		dbDiscoveryErr     error
		crListErr          error
		discovered         []repository.PackageRevision
		crItems            []porchv1alpha2.PackageRevision
		deleteErr          error
		connectivityErr    error
		wantKeep           bool
		wantRemove         bool
		wantStatus         metav1.ConditionStatus
		wantReason         string
		wantMessageContain string
	}{
		{
			name:            "sync fails before CR sync keeps the condition",
			annotated:       true,
			createV1Alpha2:  true,
			connectivityErr: errors.New("unreachable"),
			wantKeep:        true,
		},
		{
			name:           "repo not annotated removes the condition",
			createV1Alpha2: true,
			wantRemove:     true,
		},
		{
			// Rejected by v1alpha2Unavailable before the cache is touched; Ready=False reports it.
			name:      "annotated but v1alpha2 creation disabled fails the sync and keeps the condition",
			annotated: true,
			wantKeep:  true,
		},
		{
			name:               "DB discovery error is SyncFailed",
			annotated:          true,
			createV1Alpha2:     true,
			dbDiscoveryErr:     errors.New("db down"),
			wantStatus:         metav1.ConditionFalse,
			wantReason:         api.ReasonSyncFailed,
			wantMessageContain: "db down",
		},
		{
			name:               "listing existing PackageRevisions fails is SyncFailed",
			annotated:          true,
			createV1Alpha2:     true,
			crListErr:          errors.New("etcd unavailable"),
			wantStatus:         metav1.ConditionFalse,
			wantReason:         api.ReasonSyncFailed,
			wantMessageContain: "etcd unavailable",
		},
		{
			name:           "failed PackageRevision delete is PartialSyncFailure",
			annotated:      true,
			createV1Alpha2: true,
			crItems: []porchv1alpha2.PackageRevision{{
				ObjectMeta: metav1.ObjectMeta{Name: "stale-pr", Namespace: "test-ns", Labels: map[string]string{RepositoryLabel: "test-repo"}},
			}},
			deleteErr:          errors.New("delete denied"),
			wantStatus:         metav1.ConditionFalse,
			wantReason:         api.ReasonPartialSyncFailure,
			wantMessageContain: "1 of 1 PackageRevisions failed to sync: stale-pr: delete denied",
		},
		{
			// Not migrated, so the condition must not report SyncComplete.
			name:               "package with an invalid workspace name is PartialSyncFailure",
			annotated:          true,
			createV1Alpha2:     true,
			discovered:         []repository.PackageRevision{newFakePkgRev("bad-pkg", "invalid_1", porchv1alpha2.PackageRevisionLifecyclePublished)},
			wantStatus:         metav1.ConditionFalse,
			wantReason:         api.ReasonPartialSyncFailure,
			wantMessageContain: `1 of 1 PackageRevisions failed to sync: my-repo.bad-pkg.invalid_1: invalid workspace name "invalid_1"`,
		},
		{
			name:               "clean CR sync is SyncComplete",
			annotated:          true,
			createV1Alpha2:     true,
			wantStatus:         metav1.ConditionTrue,
			wantReason:         api.ReasonSyncComplete,
			wantMessageContain: "0 of 0 PackageRevisions synced",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := createTestRepo("test-repo", "test-ns")
			// The repository key used for v1alpha1 discovery needs the repository type.
			repo.Spec.Type = api.RepositoryTypeGit
			if tt.annotated {
				repo.Annotations = map[string]string{api.AnnotationKeyV1Alpha2Migration: api.AnnotationValueMigrationEnabled}
			}

			mockCache := cachetypes.NewMockCache(t)
			mockClient := mockclient.NewMockClient(t)
			mockRepository := mockRepo.NewMockRepository(t)

			// An annotated repo with v1alpha2 disabled is rejected before the cache is touched.
			rejectedEarly := tt.annotated && !tt.createV1Alpha2
			if !rejectedEarly {
				mockCache.EXPECT().CheckRepositoryConnectivity(ctx, repo).Return(tt.connectivityErr)
			}
			if !rejectedEarly && tt.connectivityErr == nil {
				mockCache.EXPECT().ValidateRepositoryHistory(ctx, repo).Return(nil)
				mockCache.EXPECT().OpenRepository(ctx, repo).Return(mockRepository, nil)
				mockRepository.EXPECT().Refresh(ctx).Return(nil)
				mockRepository.EXPECT().ListPackageRevisions(ctx, allFilter).Return(tt.discovered, nil)
				mockRepository.EXPECT().BranchCommitHash(ctx).Return("abc123", nil)

				if tt.annotated {
					// v1alpha1 revisions (including DB-only drafts) are discovered through the cache.
					mockCache.EXPECT().ListPackageRevisions(ctx, mock.Anything).Return(nil, tt.dbDiscoveryErr)
					if tt.dbDiscoveryErr == nil {
						mockClient.EXPECT().List(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevisionList"), mock.Anything, mock.Anything).
							Run(func(_ context.Context, list client.ObjectList, _ ...client.ListOption) {
								list.(*porchv1alpha2.PackageRevisionList).Items = tt.crItems
							}).Return(tt.crListErr)
						for range tt.crItems {
							mockClient.EXPECT().Delete(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision")).Return(tt.deleteErr).Once()
						}
					}
				}
			}

			r := &RepositoryReconciler{Client: mockClient, Cache: mockCache, Cfg: configtypes.RepositoryController{
				CreateV1Alpha2Rpkg: tt.createV1Alpha2,
				CacheType:          "DB",
			}}
			_, _, pkgRevSync, err := r.syncRepository(ctx, repo)

			switch {
			case tt.wantKeep:
				require.Error(t, err)
				assert.Equal(t, pkgRevSyncConditionUpdate{}, pkgRevSync)
			case tt.wantRemove:
				require.NoError(t, err)
				assert.True(t, pkgRevSync.remove)
				assert.Nil(t, pkgRevSync.condition)
			default:
				require.NoError(t, err, "PackageRevision sync problems must not fail the repository sync")
				require.NotNil(t, pkgRevSync.condition)
				assert.Equal(t, api.RepositoryPackageRevisionsSynced, pkgRevSync.condition.Type)
				assert.Equal(t, tt.wantStatus, pkgRevSync.condition.Status)
				assert.Equal(t, tt.wantReason, pkgRevSync.condition.Reason)
				assert.Contains(t, pkgRevSync.condition.Message, tt.wantMessageContain)
			}
		})
	}
}

// pkgRevSyncRetryRepo returns a Ready repository whose last full sync ended
// sinceSync ago with PackageRevisionsSynced in status/reason since sinceTransition ago.
func pkgRevSyncRetryRepo(now time.Time, status metav1.ConditionStatus, reason string, sinceTransition, sinceSync time.Duration) *api.Repository {
	repo := createTestRepo("test-repo", "test-ns")
	repo.Status = api.RepositoryStatus{
		ObservedGeneration: repo.Generation,
		LastFullSyncTime:   &metav1.Time{Time: now.Add(-sinceSync)},
		Conditions: []metav1.Condition{
			{
				Type:               api.RepositoryReady,
				Status:             metav1.ConditionTrue,
				Reason:             api.ReasonReady,
				LastTransitionTime: metav1.NewTime(now.Add(-time.Minute)),
			},
			{
				Type:               api.RepositoryPackageRevisionsSynced,
				Status:             status,
				Reason:             reason,
				LastTransitionTime: metav1.NewTime(now.Add(-sinceTransition)),
			},
		},
	}
	return repo
}

func TestDetermineSyncDecisionRetriesAfterPkgRevSyncFailure(t *testing.T) {
	now := time.Now()
	tests := []struct {
		name            string
		status          metav1.ConditionStatus
		reason          string
		sinceTransition time.Duration
		sinceSync       time.Duration
		wantFullSync    bool
	}{
		{"first partial failure retries after 5m", metav1.ConditionFalse, api.ReasonPartialSyncFailure, 6 * time.Minute, 6 * time.Minute, true},
		{"first partial failure waits 5m", metav1.ConditionFalse, api.ReasonPartialSyncFailure, 4 * time.Minute, 4 * time.Minute, false},
		{"first SyncFailed retries after 5m", metav1.ConditionFalse, api.ReasonSyncFailed, 6 * time.Minute, 6 * time.Minute, true},
		{"delay grows with the failure streak", metav1.ConditionFalse, api.ReasonPartialSyncFailure, 35 * time.Minute, 15 * time.Minute, false},
		{"grown delay elapses", metav1.ConditionFalse, api.ReasonPartialSyncFailure, 41 * time.Minute, 21 * time.Minute, true},
		{"delay is capped at 30m", metav1.ConditionFalse, api.ReasonPartialSyncFailure, 3 * time.Hour, 31 * time.Minute, true},
		{"capped delay not yet elapsed", metav1.ConditionFalse, api.ReasonPartialSyncFailure, 3 * time.Hour, 29 * time.Minute, false},
		{"clean sync does not retry", metav1.ConditionTrue, api.ReasonSyncComplete, 10 * time.Minute, 10 * time.Minute, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := pkgRevSyncRetryRepo(now, tt.status, tt.reason, tt.sinceTransition, tt.sinceSync)
			r := &RepositoryReconciler{Cfg: configtypes.RepositoryController{FullSyncFrequency: configtypes.DurationFrom(time.Hour), HealthCheckFrequency: configtypes.DurationFrom(5 * time.Minute)}}
			r.coldStartRepos.Store(repo.Namespace+"/"+repo.Name, true)

			decision := r.determineSyncDecision(context.Background(), repo)

			if tt.wantFullSync {
				assert.Equal(t, OperationFullSync, decision.Type)
				assert.True(t, decision.SyncNecessary)
			} else {
				assert.False(t, decision.SyncNecessary)
				assert.LessOrEqual(t, decision.DelayBeforeNextSync, r.Cfg.HealthCheckFrequency.Duration)
			}
		})
	}
}

func TestGetRequeueIntervalWakesForPkgRevSyncRetry(t *testing.T) {
	now := time.Now()
	repo := pkgRevSyncRetryRepo(now, metav1.ConditionFalse, api.ReasonPartialSyncFailure, 3*time.Minute, 3*time.Minute)
	r := &RepositoryReconciler{Cfg: configtypes.RepositoryController{FullSyncFrequency: configtypes.DurationFrom(time.Hour), HealthCheckFrequency: configtypes.DurationFrom(10 * time.Minute)}}

	assert.InDelta(t, (2 * time.Minute).Seconds(), r.getRequeueInterval(repo).Seconds(), 2)
}

func TestHandleSyncSchedulesPkgRevSyncRetry(t *testing.T) {
	ctx := context.Background()
	staleCR := porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "stale-pr", Namespace: "test-ns", Labels: map[string]string{RepositoryLabel: "test-repo"}},
	}

	tests := []struct {
		name     string
		deleteOK bool
		wantNext time.Duration
	}{
		{"failing again backs off by the failure streak", false, 20 * time.Minute},
		{"clean sync resets to the normal schedule", true, time.Hour},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			now := time.Now()
			// The previous full syncs have been failing for 20 minutes.
			repo := pkgRevSyncRetryRepo(now, metav1.ConditionFalse, api.ReasonPartialSyncFailure, 20*time.Minute, 10*time.Minute)
			repo.Annotations = map[string]string{api.AnnotationKeyV1Alpha2Migration: api.AnnotationValueMigrationEnabled}
			repo.Spec = api.RepositorySpec{Type: api.RepositoryTypeGit, Git: &api.GitRepository{Repo: "https://example.com/repo.git"}}

			mockCache := cachetypes.NewMockCache(t)
			mockClient := mockclient.NewMockClient(t)
			mockRepository := mockRepo.NewMockRepository(t)
			mockCache.EXPECT().CheckRepositoryConnectivity(ctx, repo).Return(nil)
			mockCache.EXPECT().ValidateRepositoryHistory(ctx, repo).Return(nil)
			mockCache.EXPECT().OpenRepository(ctx, repo).Return(mockRepository, nil)
			mockCache.EXPECT().ListPackageRevisions(ctx, mock.Anything).Return(nil, nil)
			mockRepository.EXPECT().Refresh(ctx).Return(nil)
			mockRepository.EXPECT().ListPackageRevisions(ctx, mock.Anything).Return(nil, nil)
			mockRepository.EXPECT().BranchCommitHash(ctx).Return("abc123", nil)
			mockClient.EXPECT().List(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevisionList"), mock.Anything, mock.Anything).
				Run(func(_ context.Context, list client.ObjectList, _ ...client.ListOption) {
					list.(*porchv1alpha2.PackageRevisionList).Items = []porchv1alpha2.PackageRevision{staleCR}
				}).Return(nil)
			var deleteErr error
			if !tt.deleteOK {
				deleteErr = errors.New("delete denied")
			}
			mockClient.EXPECT().Delete(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision")).Return(deleteErr)

			r := &RepositoryReconciler{Client: mockClient, Cache: mockCache, Cfg: configtypes.RepositoryController{CreateV1Alpha2Rpkg: true, CacheType: "DB", FullSyncFrequency: configtypes.DurationFrom(time.Hour)}}
			result := (&Sync{reconciler: r}).HandleSync(ctx, repo)

			require.NoError(t, result.Error)
			require.NotNil(t, result.NextSyncTime)
			assert.InDelta(t, tt.wantNext.Seconds(), time.Until(*result.NextSyncTime).Seconds(), 2)
			assert.Equal(t, *result.NextSyncTime, repo.Status.NextFullSyncTime.Time)
		})
	}
}
