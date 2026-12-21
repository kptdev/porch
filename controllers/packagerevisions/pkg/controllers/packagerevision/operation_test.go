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

package packagerevision

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	kptfilev1 "github.com/kptdev/kpt/api/kptfile/v1"
	"github.com/kptdev/porch/api/porch/key"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	porchv1alpha2 "github.com/kptdev/porch/api/porch/v1alpha2"
	configapi "github.com/kptdev/porch/api/porchconfig/v1alpha1"
	configtypes "github.com/kptdev/porch/config/types"
	"github.com/kptdev/porch/pkg/content"
	"github.com/kptdev/porch/pkg/repository"
	mockclient "github.com/kptdev/porch/test/mockery/mocks/external/sigs.k8s.io/controller-runtime/pkg/client"
	mockcachetypes "github.com/kptdev/porch/test/mockery/mocks/porch/pkg/cache/types"
	mockrepository "github.com/kptdev/porch/test/mockery/mocks/porch/pkg/repository"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func publishedUpstream(name string) porchv1alpha2.PackageRevision {
	return porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "upstream-pkg",
			RepositoryName: "upstream-repo",
			WorkspaceName:  name,
			Lifecycle:      porchv1alpha2.PackageRevisionLifecyclePublished,
		},
	}
}

// cloneSourceOf returns the source of a package cloned from the named upstream
// package revision.
func cloneSourceOf(upstreamName string) *porchv1alpha2.PackageSource {
	return &porchv1alpha2.PackageSource{CloneFrom: &porchv1alpha2.UpstreamPackage{
		UpstreamRef: &porchv1alpha2.PackageRevisionRef{Name: upstreamName},
	}}
}

// expectReadableCurrentPackage makes published package "downstream.pkg.v1", cloned from
// "upstream.pkg.v1", available to look up and read.
func expectReadableCurrentPackage(t *testing.T, mc *mockclient.MockClient, cache *mockrepository.MockPackageContentAccess) {
	mc.EXPECT().Get(mock.Anything, client.ObjectKey{Namespace: "default", Name: "downstream.pkg.v1"}, &porchv1alpha2.PackageRevision{}).
		RunAndReturn(func(_ context.Context, k client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
			pr := obj.(*porchv1alpha2.PackageRevision)
			pr.Name = k.Name
			pr.Namespace = "default"
			pr.Spec.PackageName = "pkg"
			pr.Spec.RepositoryName = "downstream"
			pr.Spec.WorkspaceName = "v1"
			pr.Spec.Lifecycle = porchv1alpha2.PackageRevisionLifecyclePublished
			pr.Spec.Source = cloneSourceOf("upstream.pkg.v1")
			return nil
		})
	content := mockrepository.NewMockPackageContent(t)
	content.EXPECT().GetResourceContents(mock.Anything).Return(map[string]string{
		"Kptfile": "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: pkg\n",
	}, nil)
	cache.EXPECT().GetPackageContent(mock.Anything, key.RepositoryKey{Namespace: "default", Name: "downstream"}, "pkg", "v1").Return(content, nil)
}

type sourceStepCase struct {
	spec      porchv1alpha2.PackageRevisionSpec
	reconcile func(*PackageRevisionReconciler, context.Context, *porchv1alpha2.PackageRevision) (*ctrl.Result, error)
	// pendingSince, when set, starts the step inside a transient-retry streak that began then.
	pendingSince time.Time
}

func sourceStepCases() map[string]sourceStepCase {
	upstreamRef := &porchv1alpha2.PackageRevisionRef{Name: "upstream.v1"}
	return map[string]sourceStepCase{
		"clone": {
			spec: porchv1alpha2.PackageRevisionSpec{Source: &porchv1alpha2.PackageSource{
				CloneFrom: &porchv1alpha2.UpstreamPackage{UpstreamRef: upstreamRef}}},
		},
		"copy": {
			spec: porchv1alpha2.PackageRevisionSpec{
				PackageName: "upstream-pkg", RepositoryName: "upstream-repo",
				Source: &porchv1alpha2.PackageSource{CopyFrom: upstreamRef}},
		},
		"upgrade": {
			spec: porchv1alpha2.PackageRevisionSpec{Source: &porchv1alpha2.PackageSource{Upgrade: &porchv1alpha2.PackageUpgradeSpec{
				OldUpstream:    porchv1alpha2.PackageRevisionRef{Name: "upstream.v1"},
				NewUpstream:    porchv1alpha2.PackageRevisionRef{Name: "upstream.v2"},
				CurrentPackage: porchv1alpha2.PackageRevisionRef{Name: "current.v1"},
			}}},
		},
		"subpackage clone": {
			spec: porchv1alpha2.PackageRevisionSpec{SubpackageOperation: &porchv1alpha2.SubpackageOperation{
				SubpackageDir: "sub",
				CloneFrom:     &porchv1alpha2.UpstreamPackage{UpstreamRef: upstreamRef}}},
			reconcile: (*PackageRevisionReconciler).subpackageStep,
		},
	}
}

// runSourceStep reconciles the source step of a draft built from tc against
// cache, and returns the Ready condition it patched and the result.
func runSourceStep(t *testing.T, cache repository.PackageContentAccess, tc sourceStepCase) (metav1.Condition, *ctrl.Result) {
	t.Helper()
	upstreams := map[string]porchv1alpha2.PackageRevision{}
	for _, name := range []string{"upstream.v1", "upstream.v2", "current.v1"} {
		upstreams[name] = publishedUpstream(name)
	}

	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: readyObjectMeta("my-repo.my-pkg.ws-1", "default", "my-repo"),
		Spec:       tc.spec,
	}
	if pr.Spec.PackageName == "" {
		pr.Spec.PackageName, pr.Spec.RepositoryName = "my-pkg", "my-repo"
	}
	pr.Spec.WorkspaceName = "ws-1"
	pr.Spec.Lifecycle = porchv1alpha2.PackageRevisionLifecycleDraft
	if !tc.pendingSince.IsZero() {
		pr.Status.Conditions = []metav1.Condition{{
			Type: porchv1alpha2.ConditionReady, Status: metav1.ConditionFalse,
			Reason: transientRetryReasonInternal, LastTransitionTime: metav1.NewTime(tc.pendingSince),
		}}
	}

	mockClient := mockclient.NewMockClient(t)
	if tc.reconcile == nil {
		expectRepoGet(mockClient, "default", pr.Spec.RepositoryName, true)
	}
	mockClient.EXPECT().Get(mock.Anything, mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision")).
		RunAndReturn(func(_ context.Context, k client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
			upstream, ok := upstreams[k.Name]
			if !ok {
				return apierrors.NewNotFound(schema.GroupResource{}, k.Name)
			}
			*obj.(*porchv1alpha2.PackageRevision) = upstream
			return nil
		}).Maybe()

	var ready metav1.Condition
	mockStatusWriter := mockclient.NewMockSubResourceWriter(t)
	mockStatusWriter.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything, mock.Anything, mock.Anything).
		Run(func(_ context.Context, obj client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) {
			for _, c := range obj.(*porchv1alpha2.PackageRevision).Status.Conditions {
				if c.Type == porchv1alpha2.ConditionReady {
					ready = c
				}
			}
		}).Return(nil)
	mockClient.EXPECT().Status().Return(mockStatusWriter)

	r := &PackageRevisionReconciler{Client: mockClient, ContentAccess: cache, Cfg: configtypes.PackageRevisionController{TransientErrorRetryDeadline: defaultTransientErrorRetryDeadline}}
	reconcile := tc.reconcile
	if reconcile == nil {
		reconcile = (*PackageRevisionReconciler).sourceStep
	}
	result, _ := reconcile(r, t.Context(), pr)
	return ready, result
}

// TestSourceRequeuesWhileCacheMissesRepository covers kptdev/porch#1373: a
// source step whose repository is missing from the cache must requeue in the
// transient-retry state, as the content read path does, not fail.
func TestSourceRequeuesWhileCacheMissesRepository(t *testing.T) {
	for name, tc := range sourceStepCases() {
		t.Run(name, func(t *testing.T) {
			cache := mockcachetypes.NewMockCache(t)
			cache.EXPECT().GetRepositories().Return(nil)

			ready, result := runSourceStep(t, content.NewAccessor(cache, nil), tc)

			assert.Contains(t, ready.Message, "not found")
			assert.Equal(t, transientRetryReasonInternal, ready.Reason, "a repository missing from the cache must stay in transient retry")
			require.NotNil(t, result)
			assert.Equal(t, reconciledRetryInterval, result.RequeueAfter)
		})
	}
}

// TestSourceFailsWhenCacheMissesPackage checks that a source step whose
// repository is in the cache but whose package is not fails at once.
func TestSourceFailsWhenCacheMissesPackage(t *testing.T) {
	for name, tc := range sourceStepCases() {
		t.Run(name, func(t *testing.T) {
			repo := mockrepository.NewMockRepository(t)
			repo.EXPECT().ListPackageRevisions(mock.Anything, mock.Anything).Return(nil, nil)
			cache := mockcachetypes.NewMockCache(t)
			cache.EXPECT().GetRepositories().Return([]*configapi.Repository{
				gitRepositorySpec("my-repo"), gitRepositorySpec("upstream-repo"),
			})
			cache.EXPECT().GetRepository(mock.Anything).Return(repo)

			ready, result := runSourceStep(t, content.NewAccessor(cache, nil), tc)

			assert.Contains(t, ready.Message, "not found")
			assert.Equal(t, porchv1alpha2.ReasonFailed, ready.Reason, "a package missing from a cached repository must fail")
			assert.Nil(t, result)
		})
	}
}

func gitRepositorySpec(name string) *configapi.Repository {
	return &configapi.Repository{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name},
		Spec: configapi.RepositorySpec{
			Type: configapi.RepositoryTypeGit,
			Git:  &configapi.GitRepository{Repo: "https://example.com/" + name + ".git", Branch: "main"},
		},
	}
}

func (r *PackageRevisionReconciler) sourceStep(ctx context.Context, pr *porchv1alpha2.PackageRevision) (*ctrl.Result, error) {
	return r.reconcileSource(ctx, pr, key.RepositoryKey{Namespace: pr.Namespace, Name: pr.Spec.RepositoryName})
}

func (r *PackageRevisionReconciler) subpackageStep(ctx context.Context, pr *porchv1alpha2.PackageRevision) (*ctrl.Result, error) {
	return r.reconcileSubpackageOperation(ctx, pr, key.RepositoryKey{Namespace: pr.Namespace, Name: pr.Spec.RepositoryName})
}

// finalizeHarness wires mocks for finalizeDraftAndUpdateStatus. Status patches are
// recorded per field manager; the readback Get mirrors the persisted completion marker
// unless markerVisible is false.
type finalizeHarness struct {
	pr            *porchv1alpha2.PackageRevision
	client        *mockclient.MockClient
	cache         *mockrepository.MockPackageContentAccess
	draft         *fakeDraftSlim
	readyPatches  []porchv1alpha2.PackageRevisionStatus
	renderPatches []porchv1alpha2.PackageRevisionStatus
	markerVisible bool
}

func newFinalizeHarness(t *testing.T) *finalizeHarness {
	h := &finalizeHarness{
		pr: &porchv1alpha2.PackageRevision{
			ObjectMeta: readyObjectMeta("test-pr", "default", "my-repo"),
			Spec: porchv1alpha2.PackageRevisionSpec{
				PackageName: "my-pkg", RepositoryName: "my-repo", WorkspaceName: "ws-1",
				Lifecycle: porchv1alpha2.PackageRevisionLifecycleDraft,
			},
		},
		client:        mockclient.NewMockClient(t),
		cache:         mockrepository.NewMockPackageContentAccess(t),
		draft:         &fakeDraftSlim{},
		markerVisible: true,
	}
	statusWriter := mockclient.NewMockSubResourceWriter(t)
	statusWriter.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything, mock.Anything, mock.Anything).
		RunAndReturn(func(_ context.Context, obj client.Object, _ client.Patch, opts ...client.SubResourcePatchOption) error {
			st := obj.(*porchv1alpha2.PackageRevision).Status
			for _, o := range opts {
				if fo, ok := o.(client.FieldOwner); ok && string(fo) == fieldManagerPRControllerRender {
					h.renderPatches = append(h.renderPatches, st)
					return nil
				}
			}
			h.readyPatches = append(h.readyPatches, st)
			return nil
		}).Maybe()
	h.client.EXPECT().Status().Return(statusWriter).Maybe()
	h.client.EXPECT().Get(mock.Anything, client.ObjectKeyFromObject(h.pr), mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Run(func(_ context.Context, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) {
			fresh := obj.(*porchv1alpha2.PackageRevision)
			*fresh = *h.pr
			if h.markerVisible && len(h.readyPatches) > 0 {
				fresh.Status.CreationSource = h.readyPatches[0].CreationSource
				fresh.Status.LastSubpackageOperationHash = h.readyPatches[0].LastSubpackageOperationHash
			}
		}).Return(nil).Maybe()
	return h
}

func (h *finalizeHarness) run(t *testing.T, creationSource, hash string) (*ctrl.Result, error) {
	r := newTestReconciler(t, h.client, h.cache)
	return r.finalizeDraftAndUpdateStatus(t.Context(), h.pr, testRepoKey, h.draft,
		map[string]string{"Kptfile": "kf"}, creationSource, hash)
}

func readyOf(st porchv1alpha2.PackageRevisionStatus) metav1.Condition {
	return conditionOf(st, porchv1alpha2.ConditionReady)
}

func conditionOf(st porchv1alpha2.PackageRevisionStatus, conditionType string) metav1.Condition {
	for _, c := range st.Conditions {
		if c.Type == conditionType {
			return c
		}
	}
	return metav1.Condition{}
}

// TestFinalizeDraftSuccess covers both callers: a source operation records
// CreationSource, a subpackage operation records LastSubpackageOperationHash.
func TestFinalizeDraftSuccess(t *testing.T) {
	tests := map[string]struct {
		creationSource, hash, wantCommitMsg string
	}{
		"source operation":     {creationSource: "clone", wantCommitMsg: "clone"},
		"subpackage operation": {hash: "sha256:abc", wantCommitMsg: "sha256:abc"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			h := newFinalizeHarness(t)
			content := mockrepository.NewMockPackageContent(t)
			content.EXPECT().Lifecycle(mock.Anything).Return("Draft").Maybe()
			setupMockContentDefaults(content)
			h.cache.EXPECT().CloseDraft(mock.Anything, testRepoKey, h.draft, 0).Return(nil)
			h.cache.EXPECT().GetPackageContent(mock.Anything, testRepoKey, "my-pkg", "ws-1").Return(content, nil)

			result, err := h.run(t, tc.creationSource, tc.hash)

			require.NoError(t, err)
			assert.Equal(t, &ctrl.Result{RequeueAfter: reconciledRetryInterval}, result)
			assert.Equal(t, map[string]string{"Kptfile": "kf"}, h.draft.resources)
			assert.Equal(t, tc.wantCommitMsg, h.draft.commitMsg)
			require.Len(t, h.readyPatches, 1)
			assert.Equal(t, tc.creationSource, h.readyPatches[0].CreationSource)
			assert.Equal(t, tc.hash, h.readyPatches[0].LastSubpackageOperationHash)
			ready := readyOf(h.readyPatches[0])
			assert.Equal(t, metav1.ConditionFalse, ready.Status)
			assert.Equal(t, porchv1alpha2.ReasonPending, ready.Reason)
			assert.Equal(t, "awaiting render", ready.Message)
			rendered := conditionOf(h.readyPatches[0], porchv1alpha2.ConditionRendered)
			assert.Equal(t, metav1.ConditionUnknown, rendered.Status)
			assert.Equal(t, "awaiting render", rendered.Message)
			assert.Empty(t, h.renderPatches)
		})
	}
}

func TestFinalizeDraftCommitFails(t *testing.T) {
	tests := map[string]struct {
		updateErr, closeErr error
		wantErr             string
	}{
		"update resources fails": {updateErr: errors.New("disk full"), wantErr: "update resources: disk full"},
		"close draft fails":      {closeErr: errors.New("push rejected"), wantErr: "close draft: push rejected"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			h := newFinalizeHarness(t)
			h.draft.updateErr = tc.updateErr
			if tc.updateErr == nil {
				h.cache.EXPECT().CloseDraft(mock.Anything, testRepoKey, h.draft, 0).Return(tc.closeErr)
			}

			result, err := h.run(t, "init", "")

			assert.Nil(t, result)
			assert.EqualError(t, err, tc.wantErr)
			require.Len(t, h.readyPatches, 1, "the failure is recorded in status")
			assert.Empty(t, h.readyPatches[0].CreationSource, "a failed commit must not record the completion marker")
			assert.Equal(t, porchv1alpha2.ReasonFailed, readyOf(h.readyPatches[0]).Reason)
		})
	}
}

// TestFinalizeDraftReadBackFails checks that failing to read the committed package back
// doesn't fail the operation: the marker is still recorded and render is still requeued.
func TestFinalizeDraftReadBackFails(t *testing.T) {
	h := newFinalizeHarness(t)
	h.cache.EXPECT().CloseDraft(mock.Anything, testRepoKey, h.draft, 0).Return(nil)
	h.cache.EXPECT().GetPackageContent(mock.Anything, testRepoKey, "my-pkg", "ws-1").Return(nil, errors.New("cache miss"))

	result, err := h.run(t, "init", "")

	require.NoError(t, err)
	assert.Equal(t, &ctrl.Result{RequeueAfter: reconciledRetryInterval}, result)
	require.Len(t, h.readyPatches, 1)
	assert.Equal(t, "init", h.readyPatches[0].CreationSource)
	assert.Equal(t, metav1.ConditionUnknown, conditionOf(h.readyPatches[0], porchv1alpha2.ConditionRendered).Status)
}

// TestFinalizeDraftInvalidatesPreviousRender checks that a subpackage operation on a package
// that was already Rendered=True never leaves the new hash next to the old Rendered=True:
// the one patch that records the hash also sets Rendered=Unknown.
func TestFinalizeDraftInvalidatesPreviousRender(t *testing.T) {
	h := newFinalizeHarness(t)
	h.pr.Status.Conditions = []metav1.Condition{
		renderedCondition(h.pr.Generation, metav1.ConditionTrue, porchv1alpha2.ReasonRendered, ""),
	}
	h.cache.EXPECT().CloseDraft(mock.Anything, testRepoKey, h.draft, 0).Return(nil)
	h.cache.EXPECT().GetPackageContent(mock.Anything, testRepoKey, "my-pkg", "ws-1").Return(nil, errors.New("cache miss"))

	_, err := h.run(t, "", "sha256:abc")

	require.NoError(t, err)
	for _, patch := range append(h.readyPatches, h.renderPatches...) {
		if patch.LastSubpackageOperationHash == "sha256:abc" {
			assert.Equal(t, metav1.ConditionUnknown, conditionOf(patch, porchv1alpha2.ConditionRendered).Status,
				"the patch recording the hash must also invalidate the previous render")
		}
	}
	require.NotEmpty(t, h.readyPatches)
}
// TestFinalizeDraftMarkerNotConfirmed checks the committed-but-unconfirmed path: within the
// deadline it requeues in the transient-retry state and keeps the marker; past the deadline
// it fails. Each case waits out the in-reconcile readback window (statusReadbackDeadline).
func TestFinalizeDraftMarkerNotConfirmed(t *testing.T) {
	tests := map[string]struct {
		streakStart  time.Time
		wantRequeue  bool
		wantReason   string
		wantErrorMsg string
	}{
		"within the deadline requeues": {
			wantRequeue: true, wantReason: transientRetryReasonInternal,
		},
		"past the deadline fails": {
			streakStart: time.Now().Add(-2 * defaultTransientErrorRetryDeadline.Duration),
			wantReason:  porchv1alpha2.ReasonFailed, wantErrorMsg: "completion status not confirmed",
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			h := newFinalizeHarness(t)
			h.markerVisible = false
			if !tc.streakStart.IsZero() {
				h.pr.Status.Conditions = []metav1.Condition{{
					Type: porchv1alpha2.ConditionReady, Status: metav1.ConditionFalse,
					Reason: transientRetryReasonInternal, LastTransitionTime: metav1.NewTime(tc.streakStart),
				}}
			}
			content := mockrepository.NewMockPackageContent(t)
			content.EXPECT().Lifecycle(mock.Anything).Return("Draft").Maybe()
			setupMockContentDefaults(content)
			h.cache.EXPECT().CloseDraft(mock.Anything, testRepoKey, h.draft, 0).Return(nil)
			h.cache.EXPECT().GetPackageContent(mock.Anything, testRepoKey, "my-pkg", "ws-1").Return(content, nil)

			result, err := h.run(t, "init", "")

			last := h.readyPatches[len(h.readyPatches)-1]
			assert.Equal(t, tc.wantReason, readyOf(last).Reason)
			if tc.wantRequeue {
				assert.Empty(t, h.renderPatches, "render is not marked until the marker is confirmed")
				require.NoError(t, err)
				assert.Equal(t, &ctrl.Result{RequeueAfter: reconciledRetryInterval}, result)
				assert.Equal(t, "init", last.CreationSource, "the retry keeps re-asserting the marker")
				assert.Equal(t, "awaiting completion-status confirmation", readyOf(last).Message)
			} else {
				assert.Nil(t, result)
				assert.ErrorContains(t, err, tc.wantErrorMsg)
				// A terminal failure marks Rendered=False, written by the render field manager.
				require.Len(t, h.renderPatches, 1)
				require.Len(t, h.renderPatches[0].Conditions, 1)
				rendered := h.renderPatches[0].Conditions[0]
				assert.Equal(t, porchv1alpha2.ConditionRendered, rendered.Type)
				assert.Equal(t, metav1.ConditionFalse, rendered.Status)
				assert.Equal(t, porchv1alpha2.ReasonFailed, rendered.Reason)
			}
		})
	}
}

// TestDraftCallsRequeueWhileCacheMissesRepository covers kptdev/porch#1386: a
// draft call in a source step whose repository is missing from the cache must
// requeue in the transient-retry state, as the cache lookups do, not fail. The
// attempt still counts as an error in the operation metric.
func TestDraftCallsRequeueWhileCacheMissesRepository(t *testing.T) {
	missing := fmt.Errorf("%w: default/my-repo", repository.ErrRepositoryNotFound)
	initSource := sourceStepCase{spec: porchv1alpha2.PackageRevisionSpec{
		Source: &porchv1alpha2.PackageSource{Init: &porchv1alpha2.PackageInitSpec{}}}}

	for name, tc := range map[string]struct {
		step      sourceStepCase
		operation string
		expect    func(*testing.T, *mockrepository.MockPackageContentAccess)
	}{
		"create new draft": {
			step:      initSource,
			operation: "InitPackageRevision",
			expect: func(_ *testing.T, cache *mockrepository.MockPackageContentAccess) {
				cache.EXPECT().CreateNewDraft(mock.Anything, mock.Anything, "my-pkg", "ws-1", "Draft").Return(nil, missing)
			},
		},
		"close draft": {
			step:      initSource,
			operation: "InitPackageRevision",
			expect: func(_ *testing.T, cache *mockrepository.MockPackageContentAccess) {
				draft := &fakeDraftSlim{}
				cache.EXPECT().CreateNewDraft(mock.Anything, mock.Anything, "my-pkg", "ws-1", "Draft").Return(draft, nil)
				cache.EXPECT().CloseDraft(mock.Anything, mock.Anything, draft, 0).Return(missing)
			},
		},
		"create draft from existing": {
			step:      sourceStepCases()["subpackage clone"],
			operation: "Subpackage ClonePackageRevision",
			expect: func(t *testing.T, cache *mockrepository.MockPackageContentAccess) {
				content := mockrepository.NewMockPackageContent(t)
				content.EXPECT().GetResourceContents(mock.Anything).Return(map[string]string{
					"Kptfile": "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: my-pkg\n",
				}, nil)
				content.EXPECT().GetLock(mock.Anything).Return(kptfilev1.Upstream{}, kptfilev1.Locator{}, nil)
				cache.EXPECT().GetPackageContent(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(content, nil)
				cache.EXPECT().CreateDraftFromExisting(mock.Anything, mock.Anything, "my-pkg", "ws-1").Return(nil, missing)
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			reader := setupMetricsReader(t)
			cache := mockrepository.NewMockPackageContentAccess(t)
			tc.expect(t, cache)

			ready, result := runSourceStep(t, cache, tc.step)

			assert.Contains(t, ready.Message, "not found")
			assert.Equal(t, transientRetryReasonInternal, ready.Reason, "a draft call on a repository missing from the cache must stay in transient retry")
			require.NotNil(t, result)
			assert.Equal(t, reconciledRetryInterval, result.RequeueAfter)
			assert.Equal(t, map[string]uint64{"error": 1}, recordedOutcomes(t, reader, tc.operation))
		})
	}
}

// TestDraftCallFailsPastDeadlineWhileCacheMissesRepository checks that a repository
// still missing from the cache once TransientErrorRetryDeadline has passed fails the
// source step instead of requeuing forever.
func TestDraftCallFailsPastDeadlineWhileCacheMissesRepository(t *testing.T) {
	reader := setupMetricsReader(t)
	cache := mockrepository.NewMockPackageContentAccess(t)
	draft := &fakeDraftSlim{}
	cache.EXPECT().CreateNewDraft(mock.Anything, mock.Anything, "my-pkg", "ws-1", "Draft").Return(draft, nil)
	cache.EXPECT().CloseDraft(mock.Anything, mock.Anything, draft, 0).
		Return(fmt.Errorf("%w: default/my-repo", repository.ErrRepositoryNotFound))

	ready, result := runSourceStep(t, cache, sourceStepCase{
		spec: porchv1alpha2.PackageRevisionSpec{
			Source: &porchv1alpha2.PackageSource{Init: &porchv1alpha2.PackageInitSpec{}}},
		pendingSince: time.Now().Add(-2 * defaultTransientErrorRetryDeadline.Duration),
	})

	assert.Equal(t, porchv1alpha2.ReasonFailed, ready.Reason)
	assert.Contains(t, ready.Message, "not found")
	assert.Nil(t, result)
	assert.Equal(t, map[string]uint64{"error": 1}, recordedOutcomes(t, reader, "InitPackageRevision"))
}
