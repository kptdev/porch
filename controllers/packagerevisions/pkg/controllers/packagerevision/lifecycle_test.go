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
	"testing"
	"time"

	kptfilev1 "github.com/kptdev/kpt/api/kptfile/v1"
	"github.com/kptdev/porch/api/porch/key"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	porchv1alpha2 "github.com/kptdev/porch/api/porch/v1alpha2"
	configapi "github.com/kptdev/porch/api/porchconfig/v1alpha1"
	"github.com/kptdev/porch/pkg/repository"
	mockclient "github.com/kptdev/porch/test/mockery/mocks/external/sigs.k8s.io/controller-runtime/pkg/client"
	mockprrstore "github.com/kptdev/porch/test/mockery/mocks/porch/pkg/prrstore"
	mockrepository "github.com/kptdev/porch/test/mockery/mocks/porch/pkg/repository"
)

func TestReconcileNoChange(t *testing.T) {
	ctx := t.Context()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-pr", Namespace: "default"}}

	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: readyObjectMeta("test-pr", "default", "my-repo"),
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "my-pkg",
			RepositoryName: "my-repo",
			WorkspaceName:  "ws-1",
			Lifecycle:      porchv1alpha2.PackageRevisionLifecycleDraft,
		},
	}

	mockClient := mockclient.NewMockClient(t)
	mockClient.EXPECT().Get(mock.Anything, req.NamespacedName, mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Run(func(_ context.Context, _ types.NamespacedName, obj client.Object, _ ...client.GetOption) {
			*obj.(*porchv1alpha2.PackageRevision) = *pr
		}).Return(nil)

	mockContent := mockrepository.NewMockPackageContent(t)
	mockContent.EXPECT().Lifecycle(mock.Anything).Return("Draft")
	setupMockContentDefaults(mockContent)

	mockCache := mockrepository.NewMockPackageContentAccess(t)
	mockCache.EXPECT().GetPackageContent(mock.Anything, mock.Anything, "my-pkg", "ws-1").Return(mockContent, nil)

	mockStatusWriter := mockclient.NewMockSubResourceWriter(t)
	mockStatusWriter.EXPECT().Patch(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)
	mockClient.EXPECT().Status().Return(mockStatusWriter)

	r := newTestReconciler(t, mockClient, mockCache)
	result, err := r.Reconcile(ctx, req)

	assert.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, result)
}

func TestReconcileLifecycleTransition(t *testing.T) {
	tests := []struct {
		name    string
		current string
		desired porchv1alpha2.PackageRevisionLifecycle
	}{
		{"Draft to Proposed", "Draft", porchv1alpha2.PackageRevisionLifecycleProposed},
		{"Draft to Published", "Draft", porchv1alpha2.PackageRevisionLifecyclePublished},
		{"Proposed to Draft", "Proposed", porchv1alpha2.PackageRevisionLifecycleDraft},
		{"Proposed to Published", "Proposed", porchv1alpha2.PackageRevisionLifecyclePublished},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-pr", Namespace: "default"}}

			pr := &porchv1alpha2.PackageRevision{
				ObjectMeta: readyObjectMeta("test-pr", "default", "my-repo"),
				Spec: porchv1alpha2.PackageRevisionSpec{
					PackageName:    "my-pkg",
					RepositoryName: "my-repo",
					WorkspaceName:  "ws-1",
					Lifecycle:      tt.desired,
				},
			}

			mockClient := mockclient.NewMockClient(t)
			mockClient.EXPECT().Get(mock.Anything, req.NamespacedName, mock.AnythingOfType("*v1alpha2.PackageRevision")).
				Run(func(_ context.Context, _ types.NamespacedName, obj client.Object, _ ...client.GetOption) {
					*obj.(*porchv1alpha2.PackageRevision) = *pr
				}).Return(nil)

			mockContent := mockrepository.NewMockPackageContent(t)
			mockContent.EXPECT().Lifecycle(mock.Anything).Return(tt.current)

			updatedContent := mockrepository.NewMockPackageContent(t)
			updatedContent.EXPECT().Lifecycle(mock.Anything).Return(string(tt.desired)).Maybe()
			setupMockContentDefaults(updatedContent)

			mockCache := mockrepository.NewMockPackageContentAccess(t)
			mockCache.EXPECT().GetPackageContent(mock.Anything, mock.Anything, "my-pkg", "ws-1").Return(mockContent, nil)
			mockCache.EXPECT().UpdateLifecycle(mock.Anything, mock.Anything, "my-pkg", "ws-1", string(tt.desired)).Return(updatedContent, nil)

			// On publish, the controller creates/updates the main-branch
			// PackageRevision directly (independent of repo sync). These calls
			// only occur for publish transitions; Maybe() keeps non-publish rows valid.
			mainContent := mockrepository.NewMockPackageContent(t)
			setupMockContentDefaults(mainContent)
			mockCache.EXPECT().GetMainPackageContent(mock.Anything, mock.Anything, "my-pkg", "ws-1").Return(mainContent, nil).Maybe()
			// Repository lookup for the ownerRef (best-effort; NotFound is fine).
			mockClient.EXPECT().Get(mock.Anything, types.NamespacedName{Namespace: "default", Name: "my-repo"}, mock.AnythingOfType("*v1alpha1.Repository")).
				Return(apierrors.NewNotFound(schema.GroupResource{}, "my-repo")).Maybe()
			// Main CR spec apply (and label List for updateLatestRevisionLabels).
			mockClient.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything, mock.Anything, mock.Anything).Return(nil).Maybe()
			mockClient.EXPECT().List(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevisionList"), mock.Anything, mock.Anything).Return(nil).Maybe()

			mockStatusWriter := mockclient.NewMockSubResourceWriter(t)
			mockStatusWriter.EXPECT().Patch(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)
			mockClient.EXPECT().Status().Return(mockStatusWriter)

			r := newTestReconciler(t, mockClient, mockCache)
			result, err := r.Reconcile(ctx, req)

			assert.NoError(t, err)
			if porchv1alpha2.LifecycleIsPublished(tt.desired) {
				// One follow-up pass rechecks latest-revision labels against concurrent sibling publishes.
				assert.Equal(t, ctrl.Result{RequeueAfter: reconciledRetryInterval}, result)
			} else {
				assert.Equal(t, ctrl.Result{}, result)
			}
		})
	}
}

func TestReconcileLifecycle_coalescedProposePublish_policyDisabled(t *testing.T) {
	ctx := t.Context()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-pr", Namespace: "default"}}

	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: readyObjectMeta("test-pr", "default", "my-repo"),
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "my-pkg",
			RepositoryName: "my-repo",
			WorkspaceName:  "ws-1",
			Lifecycle:      porchv1alpha2.PackageRevisionLifecyclePublished,
		},
	}

	mockClient := mockclient.NewMockClient(t)
	mockClient.EXPECT().Get(mock.Anything, req.NamespacedName, mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Run(func(_ context.Context, _ types.NamespacedName, obj client.Object, _ ...client.GetOption) {
			*obj.(*porchv1alpha2.PackageRevision) = *pr
		}).Return(nil)

	mockContent := mockrepository.NewMockPackageContent(t)
	mockContent.EXPECT().Lifecycle(mock.Anything).Return("Draft")
	setupMockContentDefaults(mockContent)

	proposedContent := mockrepository.NewMockPackageContent(t)
	proposedContent.EXPECT().Lifecycle(mock.Anything).Return("Proposed").Maybe()
	setupMockContentDefaults(proposedContent)

	mockCache := mockrepository.NewMockPackageContentAccess(t)
	mockCache.EXPECT().GetPackageContent(mock.Anything, mock.Anything, "my-pkg", "ws-1").Return(mockContent, nil)
	mockCache.EXPECT().UpdateLifecycle(mock.Anything, mock.Anything, "my-pkg", "ws-1", "Proposed").Return(proposedContent, nil)

	mockStatusWriter := mockclient.NewMockSubResourceWriter(t)
	mockStatusWriter.EXPECT().Patch(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)
	mockClient.EXPECT().Status().Return(mockStatusWriter)

	r := newTestReconciler(t, mockClient, mockCache)
	r.GCfg.LifecyclePolicy.AllowDirectPublicationFromDraft = false

	result, err := r.Reconcile(ctx, req)

	assert.NoError(t, err)
	assert.Equal(t, ctrl.Result{RequeueAfter: reconciledRetryInterval}, result)
}

func TestReconcileLifecycleTransitionRenderFailed(t *testing.T) {
	tests := []struct {
		name        string
		current     string
		desired     porchv1alpha2.PackageRevisionLifecycle
		wantBlocked bool
	}{
		{"Draft to Proposed is blocked", "Draft", porchv1alpha2.PackageRevisionLifecycleProposed, true},
		{"Proposed to Published is blocked", "Proposed", porchv1alpha2.PackageRevisionLifecyclePublished, true},
		// Coalesced spec: the next hop proposes or publishes on the way.
		{"Draft to DeletionProposed is blocked", "Draft", porchv1alpha2.PackageRevisionLifecycleDeletionProposed, true},
		{"Proposed to DeletionProposed is blocked", "Proposed", porchv1alpha2.PackageRevisionLifecycleDeletionProposed, true},
		{"Proposed to Draft is allowed", "Proposed", porchv1alpha2.PackageRevisionLifecycleDraft, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-pr", Namespace: "default"}}

			meta := readyObjectMeta("test-pr", "default", "my-repo")
			meta.Annotations = map[string]string{porchv1alpha2.AnnotationRenderRequest: "v2"}
			pr := &porchv1alpha2.PackageRevision{
				ObjectMeta: meta,
				Spec: porchv1alpha2.PackageRevisionSpec{
					PackageName:    "my-pkg",
					RepositoryName: "my-repo",
					WorkspaceName:  "ws-1",
					Lifecycle:      tt.desired,
				},
				Status: porchv1alpha2.PackageRevisionStatus{
					// setRenderFailed records the failed request as observed.
					ObservedPrrResourceVersion: "v2",
					Conditions: []metav1.Condition{
						renderedCondition(1, metav1.ConditionFalse, porchv1alpha2.ReasonRenderFailed, "function failed"),
					},
				},
			}

			mockClient := mockclient.NewMockClient(t)
			mockClient.EXPECT().Get(mock.Anything, req.NamespacedName, mock.AnythingOfType("*v1alpha2.PackageRevision")).
				Run(func(_ context.Context, _ types.NamespacedName, obj client.Object, _ ...client.GetOption) {
					*obj.(*porchv1alpha2.PackageRevision) = *pr
				}).Return(nil)

			mockContent := mockrepository.NewMockPackageContent(t)
			mockContent.EXPECT().Lifecycle(mock.Anything).Return(tt.current)

			mockCache := mockrepository.NewMockPackageContentAccess(t)
			mockCache.EXPECT().GetPackageContent(mock.Anything, mock.Anything, "my-pkg", "ws-1").Return(mockContent, nil)

			mockStatusWriter := mockclient.NewMockSubResourceWriter(t)
			mockClient.EXPECT().Status().Return(mockStatusWriter)

			if tt.wantBlocked {
				// No UpdateLifecycle: the mock fails the test if it is called.
				setupMockContentDefaults(mockContent)
				mockStatusWriter.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything, mock.Anything, mock.Anything).
					Run(func(_ context.Context, obj client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) {
						ready := apimeta.FindStatusCondition(obj.(*porchv1alpha2.PackageRevision).Status.Conditions, porchv1alpha2.ConditionReady)
						if assert.NotNil(t, ready) {
							assert.Equal(t, metav1.ConditionFalse, ready.Status)
							assert.Contains(t, ready.Message, "render failed: function failed")
						}
					}).Return(nil)
			} else {
				updatedContent := mockrepository.NewMockPackageContent(t)
				updatedContent.EXPECT().Lifecycle(mock.Anything).Return(string(tt.desired)).Maybe()
				setupMockContentDefaults(updatedContent)
				mockCache.EXPECT().UpdateLifecycle(mock.Anything, mock.Anything, "my-pkg", "ws-1", string(tt.desired)).Return(updatedContent, nil)
				mockStatusWriter.EXPECT().Patch(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)
			}

			r := newTestReconciler(t, mockClient, mockCache)
			result, err := r.Reconcile(ctx, req)

			assert.NoError(t, err)
			if tt.wantBlocked {
				assert.Equal(t, ctrl.Result{RequeueAfter: reconciledRetryInterval}, result)
			} else {
				assert.Equal(t, ctrl.Result{}, result)
			}
		})
	}
}

// TestReconcileRendersSourceContentAfterSpecLeftDraft tests source content renders before the lifecycle advances.
func TestReconcileRendersSourceContentAfterSpecLeftDraft(t *testing.T) {
	tests := []struct {
		name     string
		desired  porchv1alpha2.PackageRevisionLifecycle
		current  string
		rendered metav1.ConditionStatus
		next     string
	}{
		{"Proposed before the source render", porchv1alpha2.PackageRevisionLifecycleProposed, "Draft", metav1.ConditionUnknown, "Proposed"},
		{"Published after the source render failed", porchv1alpha2.PackageRevisionLifecyclePublished, "Draft", metav1.ConditionFalse, "Proposed"},
		{"Published while the content is Proposed", porchv1alpha2.PackageRevisionLifecyclePublished, "Proposed", metav1.ConditionUnknown, "Published"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-pr", Namespace: "default"}}
			renderedResources := map[string]string{"Kptfile": "rendered"}

			stored := &porchv1alpha2.PackageRevision{
				ObjectMeta: readyObjectMeta("test-pr", "default", "my-repo"),
				Spec: porchv1alpha2.PackageRevisionSpec{
					PackageName:    "my-pkg",
					RepositoryName: "my-repo",
					WorkspaceName:  "ws-1",
					Lifecycle:      tt.desired,
					Source: &porchv1alpha2.PackageSource{CloneFrom: &porchv1alpha2.UpstreamPackage{
						UpstreamRef: &porchv1alpha2.PackageRevisionRef{Name: "upstream.pkg.v1"},
					}},
				},
				Status: porchv1alpha2.PackageRevisionStatus{
					CreationSource: "clone",
					Conditions: []metav1.Condition{
						renderedCondition(1, tt.rendered, porchv1alpha2.ReasonPending, "awaiting render"),
					},
				},
			}
			readStored := func(_ context.Context, _ types.NamespacedName, obj client.Object, _ ...client.GetOption) {
				*obj.(*porchv1alpha2.PackageRevision) = *stored.DeepCopy()
			}

			mockClient := mockclient.NewMockClient(t)
			mockClient.EXPECT().Get(mock.Anything, req.NamespacedName, mock.AnythingOfType("*v1alpha2.PackageRevision")).Run(readStored).Return(nil)
			mockReader := mockclient.NewMockReader(t)
			mockReader.EXPECT().Get(mock.Anything, req.NamespacedName, mock.AnythingOfType("*v1alpha2.PackageRevision")).Run(readStored).Return(nil)

			mockStatusWriter := mockclient.NewMockSubResourceWriter(t)
			mockStatusWriter.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything, mock.Anything, mock.Anything).
				Run(func(_ context.Context, obj client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) {
					for _, c := range obj.(*porchv1alpha2.PackageRevision).Status.Conditions {
						apimeta.SetStatusCondition(&stored.Status.Conditions, c)
					}
				}).Return(nil)
			mockClient.EXPECT().Status().Return(mockStatusWriter)

			mockContent := mockrepository.NewMockPackageContent(t)
			mockContent.EXPECT().Lifecycle(mock.Anything).Return(tt.current)
			setupMockContentDefaults(mockContent)
			updatedContent := mockrepository.NewMockPackageContent(t)
			updatedContent.EXPECT().Lifecycle(mock.Anything).Return(tt.next).Maybe()
			setupMockContentDefaults(updatedContent)

			mockCache := mockrepository.NewMockPackageContentAccess(t)
			mockCache.EXPECT().GetPackageContent(mock.Anything, mock.Anything, "my-pkg", "ws-1").Return(mockContent, nil)
			mockCache.EXPECT().UpdateLifecycle(mock.Anything, mock.Anything, "my-pkg", "ws-1", tt.next).
				Run(func(context.Context, key.RepositoryKey, string, string, string) {
					assert.True(t, apimeta.IsStatusConditionTrue(stored.Status.Conditions, porchv1alpha2.ConditionRendered),
						"lifecycle advanced before the content rendered")
				}).Return(updatedContent, nil).Once()

			mockPRRStore := mockprrstore.NewMockPRRStore(t)
			mockPRRStore.EXPECT().GetResourceVersion(mock.Anything, mock.Anything).Return("v1", nil)
			mockPRRStore.EXPECT().WriteResourcesIfUnchanged(mock.Anything, mock.Anything, renderedResources, "v1").Return("v2", false, nil).Once()

			mockCache.EXPECT().GetMainPackageContent(mock.Anything, mock.Anything, "my-pkg", "ws-1").Return(mockMainContent(t), nil).Maybe()
			mockClient.EXPECT().Get(mock.Anything, types.NamespacedName{Namespace: "default", Name: "my-repo"}, mock.AnythingOfType("*v1alpha1.Repository")).
				Return(apierrors.NewNotFound(schema.GroupResource{}, "my-repo")).Maybe()
			mockClient.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything, mock.Anything, mock.Anything).Return(nil).Maybe()
			mockClient.EXPECT().List(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevisionList"), mock.Anything, mock.Anything).Return(nil).Maybe()

			r := newTestReconciler(t, mockClient, mockCache)
			r.GCfg.LifecyclePolicy.AllowDirectPublicationFromDraft = false
			r.Renderer = &mockRenderer{resources: renderedResources}
			r.PRRStore = mockPRRStore
			r.apiReader = mockReader

			_, err := r.Reconcile(ctx, req)
			require.NoError(t, err)
			assert.True(t, apimeta.IsStatusConditionTrue(stored.Status.Conditions, porchv1alpha2.ConditionRendered))
		})
	}
}

// TestReconcilePublishCreatesMainPackageRevision verifies that when a workspace
// is published, the controller creates/updates the "main" branch PackageRevision
// CR directly — independent of repository sync — mirroring v1alpha1.
func TestReconcilePublishCreatesMainPackageRevision(t *testing.T) {
	ctx := t.Context()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-pr", Namespace: "default"}}

	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: readyObjectMeta("test-pr", "default", "my-repo"),
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "my-pkg",
			RepositoryName: "my-repo",
			WorkspaceName:  "ws-1",
			Lifecycle:      porchv1alpha2.PackageRevisionLifecyclePublished,
		},
	}

	mockClient := mockclient.NewMockClient(t)
	mockClient.EXPECT().Get(mock.Anything, req.NamespacedName, mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Run(func(_ context.Context, _ types.NamespacedName, obj client.Object, _ ...client.GetOption) {
			*obj.(*porchv1alpha2.PackageRevision) = *pr
		}).Return(nil)

	// Current state is Proposed; desired is Published → fresh-publish path.
	mockContent := mockrepository.NewMockPackageContent(t)
	mockContent.EXPECT().Lifecycle(mock.Anything).Return("Proposed")

	updatedContent := mockrepository.NewMockPackageContent(t)
	updatedContent.EXPECT().Lifecycle(mock.Anything).Return("Published").Maybe()
	// Publishing assigns revision 1, which makes this the latest revision.
	updatedContent.EXPECT().Key().Return(key.PackageRevisionKey{Revision: 1}).Maybe()
	setupMockContentDefaults(updatedContent)

	// The derived main content: Revision == -1, workspace "main".
	mainContent := mockrepository.NewMockPackageContent(t)
	mainKey := key.PackageRevisionKey{
		PkgKey:        key.PackageKey{RepoKey: key.RepositoryKey{Namespace: "default", Name: "my-repo"}, Package: "my-pkg"},
		Revision:      -1,
		WorkspaceName: "main",
	}
	mainContent.EXPECT().Key().Return(mainKey).Maybe()
	mainContent.EXPECT().GetCommitInfo().Return(time.Now(), "author@example.com").Maybe()
	mainContent.EXPECT().GetLock(mock.Anything).Return(kptfilev1.Upstream{}, kptfilev1.Locator{}, nil).Maybe()
	mainContent.EXPECT().GetUpstreamLock(mock.Anything).Return(kptfilev1.Upstream{}, kptfilev1.Locator{}, nil).Maybe()
	mainContent.EXPECT().GetResourceContents(mock.Anything).Return(map[string]string{"Kptfile": "x"}, nil).Maybe()

	mockCache := mockrepository.NewMockPackageContentAccess(t)
	mockCache.EXPECT().GetPackageContent(mock.Anything, mock.Anything, "my-pkg", "ws-1").Return(mockContent, nil)
	mockCache.EXPECT().UpdateLifecycle(mock.Anything, mock.Anything, "my-pkg", "ws-1", "Published").Return(updatedContent, nil)
	// The key assertion: on publish the controller derives + writes the main revision.
	mainCalled := false
	mockCache.EXPECT().GetMainPackageContent(mock.Anything, mock.Anything, "my-pkg", "ws-1").
		Run(func(_ context.Context, _ key.RepositoryKey, _, _ string) { mainCalled = true }).
		Return(mainContent, nil)

	// Repository lookup for ownerRef (best-effort).
	repo := &configapi.Repository{ObjectMeta: metav1.ObjectMeta{Name: "my-repo", Namespace: "default", UID: "repo-uid"}}
	mockClient.EXPECT().Get(mock.Anything, types.NamespacedName{Namespace: "default", Name: "my-repo"}, mock.AnythingOfType("*v1alpha1.Repository")).
		Run(func(_ context.Context, _ types.NamespacedName, obj client.Object, _ ...client.GetOption) {
			*obj.(*configapi.Repository) = *repo
		}).Return(nil).Maybe()

	// The controller GETs the main CR first; it does not exist yet → NotFound,
	// so the controller takes the Create path (mirroring v1alpha1 create-if-absent).
	mainNN := types.NamespacedName{Namespace: "default", Name: "my-repo.my-pkg.main"}
	mockClient.EXPECT().Get(mock.Anything, mainNN, mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Return(apierrors.NewNotFound(schema.GroupResource{Group: "porch.kpt.dev", Resource: "packagerevisions"}, mainNN.Name)).Maybe()

	// Capture the main CR Create and assert its identity.
	var mainCreated *porchv1alpha2.PackageRevision
	mockClient.EXPECT().Create(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything).
		Run(func(_ context.Context, obj client.Object, _ ...client.CreateOption) {
			o := obj.(*porchv1alpha2.PackageRevision)
			if o.Spec.WorkspaceName == "main" {
				mainCreated = o
			}
		}).Return(nil).Maybe()
	mockClient.EXPECT().List(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevisionList"), mock.Anything, mock.Anything).Return(nil).Maybe()

	mockStatusWriter := mockclient.NewMockSubResourceWriter(t)
	mockStatusWriter.EXPECT().Patch(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)
	mockClient.EXPECT().Status().Return(mockStatusWriter)

	r := newTestReconciler(t, mockClient, mockCache)
	result, err := r.Reconcile(ctx, req)

	assert.NoError(t, err)
	assert.Equal(t, ctrl.Result{RequeueAfter: reconciledRetryInterval}, result)
	assert.True(t, mainCalled, "controller must derive the main revision on publish")
	if assert.NotNil(t, mainCreated, "controller must create a main PackageRevision CR when absent") {
		assert.Equal(t, "my-repo.my-pkg.main", mainCreated.Name)
		assert.Equal(t, porchv1alpha2.PackageRevisionLifecyclePublished, mainCreated.Spec.Lifecycle)
		assert.Nil(t, mainCreated.Spec.Source, "main revision must be repo-discovered (Source nil)")
		assert.Equal(t, "false", mainCreated.Labels[porchv1alpha2.LatestPackageRevisionKey])
		assert.Equal(t, "my-repo", mainCreated.Labels[porchv1alpha2.RepositoryLabelKey])
		assert.Contains(t, mainCreated.Finalizers, porchv1alpha2.PackageRevisionFinalizer)
	}
}

func TestReconcileLifecycleTransitionFailure(t *testing.T) {
	ctx := t.Context()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-pr", Namespace: "default"}}

	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: readyObjectMeta("test-pr", "default", "my-repo"),
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "my-pkg",
			RepositoryName: "my-repo",
			WorkspaceName:  "ws-1",
			Lifecycle:      porchv1alpha2.PackageRevisionLifecycleProposed,
		},
	}

	mockClient := mockclient.NewMockClient(t)
	mockClient.EXPECT().Get(mock.Anything, req.NamespacedName, mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Run(func(_ context.Context, _ types.NamespacedName, obj client.Object, _ ...client.GetOption) {
			*obj.(*porchv1alpha2.PackageRevision) = *pr
		}).Return(nil)

	mockContent := mockrepository.NewMockPackageContent(t)
	mockContent.EXPECT().Lifecycle(mock.Anything).Return("Draft")

	mockCache := mockrepository.NewMockPackageContentAccess(t)
	mockCache.EXPECT().GetPackageContent(mock.Anything, mock.Anything, "my-pkg", "ws-1").Return(mockContent, nil)
	mockCache.EXPECT().UpdateLifecycle(mock.Anything, mock.Anything, "my-pkg", "ws-1", "Proposed").Return(nil, errors.New("git push failed"))

	mockStatusWriter := mockclient.NewMockSubResourceWriter(t)
	mockStatusWriter.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything, mock.Anything, mock.Anything).
		Run(func(_ context.Context, obj client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) {
			pr := obj.(*porchv1alpha2.PackageRevision)
			assert.Len(t, pr.Status.Conditions, 1)
			assert.Equal(t, porchv1alpha2.ConditionReady, pr.Status.Conditions[0].Type)
			assert.Equal(t, metav1.ConditionFalse, pr.Status.Conditions[0].Status)
			assert.Equal(t, porchv1alpha2.ReasonFailed, pr.Status.Conditions[0].Reason)
			assert.Contains(t, pr.Status.Conditions[0].Message, "git push failed")
		}).Return(nil)
	mockClient.EXPECT().Status().Return(mockStatusWriter)

	r := newTestReconciler(t, mockClient, mockCache)
	result, err := r.Reconcile(ctx, req)

	// Non-transient failure: recorded as terminal Failed in status, no requeue.
	assert.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, result)
}

func TestReconcileLifecycleTransitionTransientFailure(t *testing.T) {
	ctx := t.Context()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-pr", Namespace: "default"}}

	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: readyObjectMeta("test-pr", "default", "my-repo"),
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "my-pkg",
			RepositoryName: "my-repo",
			WorkspaceName:  "ws-1",
			Lifecycle:      porchv1alpha2.PackageRevisionLifecycleProposed,
		},
	}

	mockClient := mockclient.NewMockClient(t)
	mockClient.EXPECT().Get(mock.Anything, req.NamespacedName, mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Run(func(_ context.Context, _ types.NamespacedName, obj client.Object, _ ...client.GetOption) {
			*obj.(*porchv1alpha2.PackageRevision) = *pr
		}).Return(nil)

	mockContent := mockrepository.NewMockPackageContent(t)
	mockContent.EXPECT().Lifecycle(mock.Anything).Return("Draft")

	mockCache := mockrepository.NewMockPackageContentAccess(t)
	mockCache.EXPECT().GetPackageContent(mock.Anything, mock.Anything, "my-pkg", "ws-1").Return(mockContent, nil)
	// Transient git failure (connection reset) during publish.
	mockCache.EXPECT().UpdateLifecycle(mock.Anything, mock.Anything, "my-pkg", "ws-1", "Proposed").Return(nil, errors.New("connection reset by peer"))

	mockStatusWriter := mockclient.NewMockSubResourceWriter(t)
	mockStatusWriter.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything, mock.Anything, mock.Anything).
		Run(func(_ context.Context, obj client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) {
			pr := obj.(*porchv1alpha2.PackageRevision)
			assert.Len(t, pr.Status.Conditions, 1)
			assert.Equal(t, porchv1alpha2.ConditionReady, pr.Status.Conditions[0].Type)
			assert.Equal(t, metav1.ConditionFalse, pr.Status.Conditions[0].Status)
			// Transient failures stay in the transient-retry state (not terminal
			// Failed) during recovery.
			assert.Equal(t, transientRetryReasonInternal, pr.Status.Conditions[0].Reason)
		}).Return(nil)
	mockClient.EXPECT().Status().Return(mockStatusWriter)

	r := newTestReconciler(t, mockClient, mockCache)
	result, err := r.Reconcile(ctx, req)

	// Transient failure: stays Pending and requeues with a delay (bounded by deadline).
	assert.NoError(t, err)
	assert.Equal(t, ctrl.Result{RequeueAfter: reconciledRetryInterval}, result)
}

// TestReconcileNonLatestPublishedDoesNotRefreshMain verifies that re-reconciling a
// non-latest published revision (v1 while v2 is the latest) does NOT refresh the
// main CR — only the latest revision should, else main's HEAD-tracking status
// would be overwritten with stale metadata.
func TestReconcileNonLatestPublishedDoesNotRefreshMain(t *testing.T) {
	ctx := t.Context()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "my-repo.my-pkg.v1", Namespace: "default"}}

	// pr is v1 (revision 1), already Published.
	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: readyObjectMeta("my-repo.my-pkg.v1", "default", "my-repo"),
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "my-pkg",
			RepositoryName: "my-repo",
			WorkspaceName:  "v1",
			Lifecycle:      porchv1alpha2.PackageRevisionLifecyclePublished,
		},
		Status: porchv1alpha2.PackageRevisionStatus{Revision: 1},
	}

	mockClient := mockclient.NewMockClient(t)
	mockClient.EXPECT().Get(mock.Anything, req.NamespacedName, mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Run(func(_ context.Context, _ types.NamespacedName, obj client.Object, _ ...client.GetOption) {
			*obj.(*porchv1alpha2.PackageRevision) = *pr
		}).Return(nil)

	// Content lifecycle already matches the desired Published lifecycle.
	content := mockrepository.NewMockPackageContent(t)
	content.EXPECT().Lifecycle(mock.Anything).Return("Published")
	setupMockContentDefaults(content)

	mockCache := mockrepository.NewMockPackageContentAccess(t)
	mockCache.EXPECT().GetPackageContent(mock.Anything, mock.Anything, "my-pkg", "v1").Return(content, nil)
	// GetMainPackageContent must NOT be called: v1 is not the latest. (No expectation
	// set → mockery fails the test if it is invoked.)

	// updateLatestRevisionLabels List: v2 (revision 2) is the latest, not v1.
	mockClient.EXPECT().List(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevisionList"), mock.Anything, mock.Anything).
		Run(func(_ context.Context, list client.ObjectList, _ ...client.ListOption) {
			*list.(*porchv1alpha2.PackageRevisionList) = porchv1alpha2.PackageRevisionList{
				Items: []porchv1alpha2.PackageRevision{
					{
						ObjectMeta: metav1.ObjectMeta{Name: "my-repo.my-pkg.v1", Namespace: "default",
							Labels: map[string]string{porchv1alpha2.LatestPackageRevisionKey: "false"}},
						Spec:   porchv1alpha2.PackageRevisionSpec{Lifecycle: porchv1alpha2.PackageRevisionLifecyclePublished},
						Status: porchv1alpha2.PackageRevisionStatus{Revision: 1},
					},
					{
						ObjectMeta: metav1.ObjectMeta{Name: "my-repo.my-pkg.v2", Namespace: "default",
							Labels: map[string]string{porchv1alpha2.LatestPackageRevisionKey: "true"}},
						Spec:   porchv1alpha2.PackageRevisionSpec{Lifecycle: porchv1alpha2.PackageRevisionLifecyclePublished},
						Status: porchv1alpha2.PackageRevisionStatus{Revision: 2},
					},
				},
			}
		}).Return(nil)
	// Labels already correct (v1=false, v2=true), so no label Patch expected.

	mockStatusWriter := mockclient.NewMockSubResourceWriter(t)
	mockStatusWriter.EXPECT().Patch(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)
	mockClient.EXPECT().Status().Return(mockStatusWriter)

	r := newTestReconciler(t, mockClient, mockCache)
	result, err := r.Reconcile(ctx, req)

	assert.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, result)
}

// TestReconcilePublishedAndDeletionProposedAreNotDistinguished verifies that switching
// between Published and DeletionProposed makes no content update and converges.
func TestReconcilePublishedAndDeletionProposedAreNotDistinguished(t *testing.T) {
	tests := []struct {
		name    string
		current string
		desired porchv1alpha2.PackageRevisionLifecycle
	}{
		{"Published to DeletionProposed", "Published", porchv1alpha2.PackageRevisionLifecycleDeletionProposed},
		{"DeletionProposed to Published", "DeletionProposed", porchv1alpha2.PackageRevisionLifecyclePublished},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "my-repo.my-pkg.v1", Namespace: "default"}}
			pr := &porchv1alpha2.PackageRevision{
				ObjectMeta: readyObjectMeta("my-repo.my-pkg.v1", "default", "my-repo"),
				Spec: porchv1alpha2.PackageRevisionSpec{
					PackageName:    "my-pkg",
					RepositoryName: "my-repo",
					WorkspaceName:  "v1",
					Lifecycle:      tt.desired,
				},
				Status: porchv1alpha2.PackageRevisionStatus{Revision: 1},
			}
			mockClient := mockclient.NewMockClient(t)
			mockClient.EXPECT().Get(mock.Anything, req.NamespacedName, mock.AnythingOfType("*v1alpha2.PackageRevision")).
				Run(func(_ context.Context, _ types.NamespacedName, obj client.Object, _ ...client.GetOption) {
					*obj.(*porchv1alpha2.PackageRevision) = *pr
				}).Return(nil)
			content := mockrepository.NewMockPackageContent(t)
			content.EXPECT().Lifecycle(mock.Anything).Return(tt.current)
			setupMockContentDefaults(content)
			// No UpdateLifecycle expectation: the mock fails the test if it is called.
			mockCache := mockrepository.NewMockPackageContentAccess(t)
			mockCache.EXPECT().GetPackageContent(mock.Anything, mock.Anything, "my-pkg", "v1").Return(content, nil)
			mockClient.EXPECT().List(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevisionList"), mock.Anything, mock.Anything).
				Run(func(_ context.Context, list client.ObjectList, _ ...client.ListOption) {
					*list.(*porchv1alpha2.PackageRevisionList) = porchv1alpha2.PackageRevisionList{
						Items: []porchv1alpha2.PackageRevision{
							{
								ObjectMeta: metav1.ObjectMeta{Name: "my-repo.my-pkg.v1", Namespace: "default",
									Labels: map[string]string{porchv1alpha2.LatestPackageRevisionKey: "false"}},
								Spec:   porchv1alpha2.PackageRevisionSpec{Lifecycle: tt.desired},
								Status: porchv1alpha2.PackageRevisionStatus{Revision: 1},
							},
							{
								ObjectMeta: metav1.ObjectMeta{Name: "my-repo.my-pkg.v2", Namespace: "default",
									Labels: map[string]string{porchv1alpha2.LatestPackageRevisionKey: "true"}},
								Spec:   porchv1alpha2.PackageRevisionSpec{Lifecycle: porchv1alpha2.PackageRevisionLifecyclePublished},
								Status: porchv1alpha2.PackageRevisionStatus{Revision: 2},
							},
						},
					}
				}).Return(nil)
			mockStatusWriter := mockclient.NewMockSubResourceWriter(t)
			mockStatusWriter.EXPECT().Patch(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)
			mockClient.EXPECT().Status().Return(mockStatusWriter)

			r := newTestReconciler(t, mockClient, mockCache)
			result, err := r.Reconcile(ctx, req)
			assert.NoError(t, err)
			assert.Equal(t, ctrl.Result{}, result)
		})
	}
}

func TestReconcileGetPackageContentFailure(t *testing.T) {
	ctx := t.Context()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-pr", Namespace: "default"}}

	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: readyObjectMeta("test-pr", "default", "my-repo"),
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "my-pkg",
			RepositoryName: "my-repo",
			WorkspaceName:  "ws-1",
			Lifecycle:      porchv1alpha2.PackageRevisionLifecycleDraft,
		},
	}

	mockClient := mockclient.NewMockClient(t)
	mockClient.EXPECT().Get(mock.Anything, req.NamespacedName, mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Run(func(_ context.Context, _ types.NamespacedName, obj client.Object, _ ...client.GetOption) {
			*obj.(*porchv1alpha2.PackageRevision) = *pr
		}).Return(nil)

	mockCache := mockrepository.NewMockPackageContentAccess(t)
	mockCache.EXPECT().GetPackageContent(mock.Anything, mock.Anything, "my-pkg", "ws-1").Return(nil, errors.New("repository not found"))

	mockStatusWriter := mockclient.NewMockSubResourceWriter(t)
	mockStatusWriter.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything, mock.Anything, mock.Anything).
		Run(func(_ context.Context, obj client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) {
			pr := obj.(*porchv1alpha2.PackageRevision)
			assert.Len(t, pr.Status.Conditions, 1)
			assert.Equal(t, metav1.ConditionFalse, pr.Status.Conditions[0].Status)
			// Transient (e.g. repository cache not ready yet) → transient-retry
			// state, not Failed, since the reconcile requeues to retry rather than
			// giving up.
			assert.Equal(t, transientRetryReasonInternal, pr.Status.Conditions[0].Reason)
		}).Return(nil)
	mockClient.EXPECT().Status().Return(mockStatusWriter)

	r := newTestReconciler(t, mockClient, mockCache)
	result, err := r.Reconcile(ctx, req)

	// Must requeue so the package self-heals once the content cache is ready,
	// instead of being left permanently stuck Ready=False.
	assert.NoError(t, err)
	assert.Equal(t, reconciledRetryInterval, result.RequeueAfter)
}

// TestReconcileGetPackageContentFailureEscalates verifies that when the content
// lookup has already been failing (Ready=False/Pending) for longer than
// transientErrorDeadline, the controller escalates to a terminal Failed
// condition and stops requeuing, rather than retrying forever.
func TestReconcileGetPackageContentFailureEscalates(t *testing.T) {
	ctx := t.Context()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-pr", Namespace: "default"}}

	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: readyObjectMeta("test-pr", "default", "my-repo"),
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "my-pkg",
			RepositoryName: "my-repo",
			WorkspaceName:  "ws-1",
			Lifecycle:      porchv1alpha2.PackageRevisionLifecycleDraft,
		},
		Status: porchv1alpha2.PackageRevisionStatus{
			Conditions: []metav1.Condition{{
				Type:    porchv1alpha2.ConditionReady,
				Status:  metav1.ConditionFalse,
				Reason:  transientRetryReasonInternal,
				Message: "repository not found",
				// First entered the transient-retry state well before the deadline.
				LastTransitionTime: metav1.NewTime(time.Now().Add(-2 * defaultTransientErrorRetryDeadline.Duration)),
			}},
		},
	}

	mockClient := mockclient.NewMockClient(t)
	mockClient.EXPECT().Get(mock.Anything, req.NamespacedName, mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Run(func(_ context.Context, _ types.NamespacedName, obj client.Object, _ ...client.GetOption) {
			*obj.(*porchv1alpha2.PackageRevision) = *pr
		}).Return(nil)

	mockCache := mockrepository.NewMockPackageContentAccess(t)
	mockCache.EXPECT().GetPackageContent(mock.Anything, mock.Anything, "my-pkg", "ws-1").Return(nil, errors.New("repository not found"))

	mockStatusWriter := mockclient.NewMockSubResourceWriter(t)
	mockStatusWriter.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything, mock.Anything, mock.Anything).
		Run(func(_ context.Context, obj client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) {
			pr := obj.(*porchv1alpha2.PackageRevision)
			assert.Len(t, pr.Status.Conditions, 1)
			assert.Equal(t, metav1.ConditionFalse, pr.Status.Conditions[0].Status)
			// Past the deadline → escalated to terminal Failed.
			assert.Equal(t, porchv1alpha2.ReasonFailed, pr.Status.Conditions[0].Reason)
		}).Return(nil)
	mockClient.EXPECT().Status().Return(mockStatusWriter)

	r := newTestReconciler(t, mockClient, mockCache)
	result, err := r.Reconcile(ctx, req)

	// Escalated: no error, and NOT requeued (gives up until next watch/resync).
	assert.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, result)
}

// TestReconcileGetPackageContentNonTransientFails verifies that a non-transient
// content lookup error (e.g. a malformed package key) is treated as terminal
// Failed immediately, without requeuing Pending for the whole deadline.
func TestReconcileGetPackageContentNonTransientFails(t *testing.T) {
	ctx := t.Context()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-pr", Namespace: "default"}}

	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: readyObjectMeta("test-pr", "default", "my-repo"),
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "my-pkg",
			RepositoryName: "my-repo",
			WorkspaceName:  "ws-1",
			Lifecycle:      porchv1alpha2.PackageRevisionLifecycleDraft,
		},
	}

	mockClient := mockclient.NewMockClient(t)
	mockClient.EXPECT().Get(mock.Anything, req.NamespacedName, mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Run(func(_ context.Context, _ types.NamespacedName, obj client.Object, _ ...client.GetOption) {
			*obj.(*porchv1alpha2.PackageRevision) = *pr
		}).Return(nil)

	mockCache := mockrepository.NewMockPackageContentAccess(t)
	// Non-transient error (not matched by IsTransientError patterns).
	mockCache.EXPECT().GetPackageContent(mock.Anything, mock.Anything, "my-pkg", "ws-1").Return(nil, errors.New("malformed package key"))

	mockStatusWriter := mockclient.NewMockSubResourceWriter(t)
	mockStatusWriter.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything, mock.Anything, mock.Anything).
		Run(func(_ context.Context, obj client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) {
			pr := obj.(*porchv1alpha2.PackageRevision)
			assert.Len(t, pr.Status.Conditions, 1)
			assert.Equal(t, metav1.ConditionFalse, pr.Status.Conditions[0].Status)
			// Non-transient → terminal Failed immediately, not Pending.
			assert.Equal(t, porchv1alpha2.ReasonFailed, pr.Status.Conditions[0].Reason)
		}).Return(nil)
	mockClient.EXPECT().Status().Return(mockStatusWriter)

	r := newTestReconciler(t, mockClient, mockCache)
	result, err := r.Reconcile(ctx, req)

	// Terminal: no error, no requeue.
	assert.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, result)
}

// --- Source execution tests ---

// TestHandleContentReadError pins the three outcomes of a failed content read: a
// non-transient error fails at once, a transient one inside the deadline requeues while
// keeping the streak's start, and one past the deadline fails.
func TestHandleContentReadError(t *testing.T) {
	transientErr := repository.ErrRepositoryNotFound
	streakStart := time.Now().Add(-time.Second).Truncate(time.Second)

	tests := map[string]struct {
		pr           *porchv1alpha2.PackageRevision
		err          error
		wantRequeue  bool
		wantReason   string
		wantSameTime bool
	}{
		"non-transient error fails": {
			pr: basePR(), err: errors.New("malformed package key"), wantReason: porchv1alpha2.ReasonFailed,
		},
		"transient error within deadline requeues and keeps the streak start": {
			pr: transientStreakPR(streakStart), err: transientErr,
			wantRequeue: true, wantReason: transientRetryReasonInternal, wantSameTime: true,
		},
		"first transient error requeues with a fresh start": {
			pr: basePR(), err: transientErr, wantRequeue: true, wantReason: transientRetryReasonInternal,
		},
		"transient error past the deadline fails": {
			pr:  transientStreakPR(time.Now().Add(-2 * defaultTransientErrorRetryDeadline.Duration)),
			err: transientErr, wantReason: porchv1alpha2.ReasonFailed,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			mockClient := mockclient.NewMockClient(t)
			captured := captureStatusPatch(t, mockClient)
			r := newTestReconciler(t, mockClient, mockrepository.NewMockPackageContentAccess(t))
			previousStart := pendingSince(tc.pr)

			result := r.handleContentReadError(t.Context(), tc.pr, tc.err)

			if tc.wantRequeue {
				assert.Equal(t, ctrl.Result{RequeueAfter: reconciledRetryInterval}, result)
			} else {
				assert.Equal(t, ctrl.Result{}, result)
			}
			require.Len(t, captured.Conditions, 1)
			cond := captured.Conditions[0]
			assert.Equal(t, metav1.ConditionFalse, cond.Status)
			assert.Equal(t, tc.wantReason, cond.Reason)
			assert.Equal(t, tc.err.Error(), cond.Message)
			if tc.wantSameTime {
				assert.Equal(t, previousStart, cond.LastTransitionTime.Time)
			} else {
				assert.WithinDuration(t, time.Now(), cond.LastTransitionTime.Time, 5*time.Second)
			}
		})
	}
}
