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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	porchv1alpha2 "github.com/kptdev/porch/api/porch/v1alpha2"
	configapi "github.com/kptdev/porch/api/porchconfig/v1alpha1"
	"github.com/kptdev/porch/pkg/lifecycle"
	mockclient "github.com/kptdev/porch/test/mockery/mocks/external/sigs.k8s.io/controller-runtime/pkg/client"
	mockrepository "github.com/kptdev/porch/test/mockery/mocks/porch/pkg/repository"
)

// setupMockContentDefaults adds common Maybe() expectations for PackageContent methods
// that updateStatus may call.
func setupMockContentDefaults(m *mockrepository.MockPackageContent) {
	m.EXPECT().Key().Return(key.PackageRevisionKey{}).Maybe()
	m.EXPECT().GetCommitInfo().Return(time.Time{}, "").Maybe()
	m.EXPECT().GetLock(mock.Anything).Return(kptfilev1.Upstream{}, kptfilev1.Locator{}, nil).Maybe()
	m.EXPECT().GetUpstreamLock(mock.Anything).Return(kptfilev1.Upstream{}, kptfilev1.Locator{}, nil).Maybe()
	m.EXPECT().GetResourceContents(mock.Anything).Return(map[string]string{"Kptfile": "test"}, nil).Maybe()
}

// expectRepoGet stubs a Repository lookup returning a repo in the given namespace/name.
// When migrated is true the repo carries the v1alpha2-migration annotation.
// Used by source-execution tests to satisfy the reconcileSource migration guard.
func expectRepoGet(mockClient *mockclient.MockClient, namespace, name string, migrated bool) {
	mockClient.EXPECT().Get(mock.Anything, types.NamespacedName{Namespace: namespace, Name: name}, mock.AnythingOfType("*v1alpha1.Repository")).
		Run(func(_ context.Context, _ types.NamespacedName, obj client.Object, _ ...client.GetOption) {
			repo := configapi.Repository{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}}
			if migrated {
				repo.Annotations = map[string]string{configapi.AnnotationKeyV1Alpha2Migration: configapi.AnnotationValueMigrationEnabled}
			}
			*obj.(*configapi.Repository) = repo
		}).Return(nil)
}

// mockMainContent returns a MockPackageContent representing the derived "main"
// revision (Revision == -1, workspace "main") for repo "my-repo"/pkg "my-pkg".
func mockMainContent(t *testing.T) *mockrepository.MockPackageContent {
	m := mockrepository.NewMockPackageContent(t)
	m.EXPECT().Key().Return(key.PackageRevisionKey{
		PkgKey:        key.PackageKey{RepoKey: key.RepositoryKey{Namespace: "default", Name: "my-repo"}, Package: "my-pkg"},
		Revision:      -1,
		WorkspaceName: "main",
	}).Maybe()
	m.EXPECT().GetCommitInfo().Return(time.Now(), "author@example.com").Maybe()
	m.EXPECT().GetLock(mock.Anything).Return(kptfilev1.Upstream{}, kptfilev1.Locator{}, nil).Maybe()
	m.EXPECT().GetUpstreamLock(mock.Anything).Return(kptfilev1.Upstream{}, kptfilev1.Locator{}, nil).Maybe()
	m.EXPECT().GetResourceContents(mock.Anything).Return(map[string]string{"Kptfile": "x"}, nil).Maybe()
	return m
}

func newTestReconciler(mockClient *mockclient.MockClient, cache *mockrepository.MockContentCache) *PackageRevisionReconciler {
	return &PackageRevisionReconciler{
		Client:                      mockClient,
		ContentCache:                cache,
		TransientErrorRetryDeadline: defaultTransientErrorRetryDeadline,
		LifecyclePolicy:             lifecycle.Options{AllowDirectPublicationFromDraft: true},
	}
}

// readyObjectMeta returns a standard ObjectMeta with finalizer and ownerReference already set,
// representing a PR that has already been reconciled at least once.
func readyObjectMeta(name, namespace, repoName string) metav1.ObjectMeta {
	controller := true
	blockOwnerDeletion := true
	return metav1.ObjectMeta{
		Name:       name,
		Namespace:  namespace,
		Finalizers: []string{porchv1alpha2.PackageRevisionFinalizer},
		// A PR that has already been reconciled carries both self-healing labels, so
		// the top-of-Reconcile ensure* calls are no-ops in these tests.
		Labels: map[string]string{
			porchv1alpha2.RepositoryLabelKey:       repoName,
			porchv1alpha2.LatestPackageRevisionKey: "false",
		},
		OwnerReferences: []metav1.OwnerReference{{
			APIVersion:         configapi.GroupVersion.Identifier(),
			Kind:               configapi.TypeRepository.Kind,
			Name:               repoName,
			UID:                "repo-uid",
			Controller:         &controller,
			BlockOwnerDeletion: &blockOwnerDeletion,
		}},
	}
}

func TestReconcileNotFound(t *testing.T) {
	ctx := t.Context()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "missing-pr", Namespace: "default"}}

	mockClient := mockclient.NewMockClient(t)
	mockClient.EXPECT().Get(mock.Anything, req.NamespacedName, &porchv1alpha2.PackageRevision{}).
		Return(apierrors.NewNotFound(schema.GroupResource{}, "missing-pr"))

	r := newTestReconciler(mockClient, mockrepository.NewMockContentCache(t))
	result, err := r.Reconcile(ctx, req)

	assert.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, result)
}

func TestReconcileGetError(t *testing.T) {
	ctx := t.Context()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-pr", Namespace: "default"}}

	mockClient := mockclient.NewMockClient(t)
	mockClient.EXPECT().Get(mock.Anything, req.NamespacedName, &porchv1alpha2.PackageRevision{}).
		Return(errors.New("api server unavailable"))

	r := newTestReconciler(mockClient, mockrepository.NewMockContentCache(t))
	_, err := r.Reconcile(ctx, req)

	assert.Error(t, err)
}

func TestReconcileFinalizerAddedWhenMissing(t *testing.T) {
	ctx := t.Context()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-pr", Namespace: "default"}}

	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default"},
		Spec: porchv1alpha2.PackageRevisionSpec{
			RepositoryName: "my-repo",
		},
	}

	repo := &configapi.Repository{
		ObjectMeta: metav1.ObjectMeta{Name: "my-repo", Namespace: "default", UID: "repo-uid-123"},
	}

	mockClient := mockclient.NewMockClient(t)
	mockClient.EXPECT().Get(mock.Anything, req.NamespacedName, mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Run(func(_ context.Context, _ types.NamespacedName, obj client.Object, _ ...client.GetOption) {
			*obj.(*porchv1alpha2.PackageRevision) = *pr
		}).Return(nil)
	mockClient.EXPECT().Get(mock.Anything, types.NamespacedName{Namespace: "default", Name: "my-repo"}, mock.AnythingOfType("*v1alpha1.Repository")).
		Run(func(_ context.Context, _ types.NamespacedName, obj client.Object, _ ...client.GetOption) {
			*obj.(*configapi.Repository) = *repo
		}).Return(nil)
	mockClient.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything).
		Run(func(_ context.Context, obj client.Object, _ client.Patch, _ ...client.PatchOption) {
			pr := obj.(*porchv1alpha2.PackageRevision)
			assert.Contains(t, pr.GetFinalizers(), porchv1alpha2.PackageRevisionFinalizer)
			require.Len(t, pr.OwnerReferences, 1)
			assert.Equal(t, "my-repo", pr.OwnerReferences[0].Name)
			assert.Equal(t, types.UID("repo-uid-123"), pr.OwnerReferences[0].UID)
			assert.Equal(t, configapi.TypeRepository.Kind, pr.OwnerReferences[0].Kind)
			require.NotNil(t, pr.OwnerReferences[0].Controller)
			assert.True(t, *pr.OwnerReferences[0].Controller)
			require.NotNil(t, pr.OwnerReferences[0].BlockOwnerDeletion)
			assert.True(t, *pr.OwnerReferences[0].BlockOwnerDeletion)
		}).Return(nil)

	r := newTestReconciler(mockClient, mockrepository.NewMockContentCache(t))
	result, err := r.Reconcile(ctx, req)

	assert.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, result)
}

func TestReconcileFinalizerAddPatchFails(t *testing.T) {
	ctx := t.Context()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-pr", Namespace: "default"}}

	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default"},
		Spec: porchv1alpha2.PackageRevisionSpec{
			Lifecycle:      porchv1alpha2.PackageRevisionLifecycleDraft,
			RepositoryName: "my-repo",
		},
	}

	repo := &configapi.Repository{
		ObjectMeta: metav1.ObjectMeta{Name: "my-repo", Namespace: "default", UID: "repo-uid-123"},
	}

	mockClient := mockclient.NewMockClient(t)
	mockClient.EXPECT().Get(mock.Anything, req.NamespacedName, mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Run(func(_ context.Context, _ types.NamespacedName, obj client.Object, _ ...client.GetOption) {
			*obj.(*porchv1alpha2.PackageRevision) = *pr
		}).Return(nil)
	mockClient.EXPECT().Get(mock.Anything, types.NamespacedName{Namespace: "default", Name: "my-repo"}, mock.AnythingOfType("*v1alpha1.Repository")).
		Run(func(_ context.Context, _ types.NamespacedName, obj client.Object, _ ...client.GetOption) {
			*obj.(*configapi.Repository) = *repo
		}).Return(nil)
	mockClient.EXPECT().Patch(mock.Anything, mock.Anything, mock.Anything).Return(errors.New("conflict"))

	r := newTestReconciler(mockClient, mockrepository.NewMockContentCache(t))
	_, err := r.Reconcile(ctx, req)

	assert.Error(t, err)
	assert.Contains(t, err.Error(), "failed to patch finalizer/ownerReference")
}

func TestReconcileDeletionBlockedWhenPublishedAndRepoExists(t *testing.T) {
	ctx := t.Context()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-pr", Namespace: "default"}}

	now := metav1.Now()
	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "test-pr",
			Namespace:         "default",
			DeletionTimestamp: &now,
			Finalizers:        []string{porchv1alpha2.PackageRevisionFinalizer},
		},
		Spec: porchv1alpha2.PackageRevisionSpec{
			Lifecycle:      porchv1alpha2.PackageRevisionLifecyclePublished,
			RepositoryName: "my-repo",
		},
	}

	repo := &configapi.Repository{
		ObjectMeta: metav1.ObjectMeta{Name: "my-repo", Namespace: "default", UID: "repo-uid-123"},
	}

	mockClient := mockclient.NewMockClient(t)
	mockClient.EXPECT().Get(mock.Anything, req.NamespacedName, mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Run(func(_ context.Context, _ types.NamespacedName, obj client.Object, _ ...client.GetOption) {
			*obj.(*porchv1alpha2.PackageRevision) = *pr
		}).Return(nil)
	mockClient.EXPECT().Get(mock.Anything, types.NamespacedName{Namespace: "default", Name: "my-repo"}, mock.AnythingOfType("*v1alpha1.Repository")).
		Run(func(_ context.Context, _ types.NamespacedName, obj client.Object, _ ...client.GetOption) {
			*obj.(*configapi.Repository) = *repo
		}).Return(nil)
	// No Patch expected — finalizer must NOT be removed.

	r := newTestReconciler(mockClient, mockrepository.NewMockContentCache(t))
	result, err := r.Reconcile(ctx, req)

	assert.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, result)
}

func TestReconcileDeletionAllowedWhenPublishedButRepoGone(t *testing.T) {
	ctx := t.Context()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-pr", Namespace: "default"}}

	now := metav1.Now()
	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "test-pr",
			Namespace:         "default",
			DeletionTimestamp: &now,
			Finalizers:        []string{porchv1alpha2.PackageRevisionFinalizer},
		},
		Spec: porchv1alpha2.PackageRevisionSpec{
			Lifecycle:      porchv1alpha2.PackageRevisionLifecyclePublished,
			RepositoryName: "deleted-repo",
		},
	}

	var patched bool
	mockClient := mockclient.NewMockClient(t)
	mockClient.EXPECT().Get(mock.Anything, req.NamespacedName, mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Run(func(_ context.Context, _ types.NamespacedName, obj client.Object, _ ...client.GetOption) {
			*obj.(*porchv1alpha2.PackageRevision) = *pr
		}).Return(nil)
	mockClient.EXPECT().Get(mock.Anything, types.NamespacedName{Namespace: "default", Name: "deleted-repo"}, mock.AnythingOfType("*v1alpha1.Repository")).
		Return(apierrors.NewNotFound(schema.GroupResource{}, "deleted-repo"))
	mockClient.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything).
		Run(func(_ context.Context, obj client.Object, _ client.Patch, _ ...client.PatchOption) {
			patched = true
			assert.NotContains(t, obj.GetFinalizers(), porchv1alpha2.PackageRevisionFinalizer)
		}).Return(nil)
	// No List expected — updateLatestRevisionLabels is skipped when repo is gone.

	mockCache := mockrepository.NewMockContentCache(t)
	mockCache.EXPECT().DeletePackage(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)

	r := newTestReconciler(mockClient, mockCache)
	result, err := r.Reconcile(ctx, req)

	assert.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, result)
	assert.True(t, patched, "finalizer should be removed when repo is gone")
}

func TestReconcileDeletionAllowedForDraft(t *testing.T) {
	ctx := t.Context()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-pr", Namespace: "default"}}

	now := metav1.Now()
	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "test-pr",
			Namespace:         "default",
			DeletionTimestamp: &now,
			Finalizers:        []string{porchv1alpha2.PackageRevisionFinalizer},
		},
		Spec: porchv1alpha2.PackageRevisionSpec{
			Lifecycle: porchv1alpha2.PackageRevisionLifecycleDraft,
		},
	}

	var patched bool
	mockClient := mockclient.NewMockClient(t)
	mockClient.EXPECT().Get(mock.Anything, req.NamespacedName, mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Run(func(_ context.Context, _ types.NamespacedName, obj client.Object, _ ...client.GetOption) {
			*obj.(*porchv1alpha2.PackageRevision) = *pr
		}).Return(nil)
	mockClient.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything).
		Run(func(_ context.Context, obj client.Object, _ client.Patch, _ ...client.PatchOption) {
			patched = true
			assert.NotContains(t, obj.GetFinalizers(), porchv1alpha2.PackageRevisionFinalizer)
		}).Return(nil)
	// updateLatestRevisionLabels is called after finalizer removal
	mockClient.EXPECT().List(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevisionList"), mock.Anything, mock.Anything).Return(nil)

	mockCache := mockrepository.NewMockContentCache(t)
	mockCache.EXPECT().DeletePackage(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)

	r := newTestReconciler(mockClient, mockCache)
	result, err := r.Reconcile(ctx, req)

	assert.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, result)
	assert.True(t, patched, "finalizer should have been removed for Draft package")
}

func TestReconcileDeletionAllowedWhenDeletionProposed(t *testing.T) {
	ctx := t.Context()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-pr", Namespace: "default"}}

	now := metav1.Now()
	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "test-pr",
			Namespace:         "default",
			DeletionTimestamp: &now,
			Finalizers:        []string{porchv1alpha2.PackageRevisionFinalizer},
		},
		Spec: porchv1alpha2.PackageRevisionSpec{
			Lifecycle: porchv1alpha2.PackageRevisionLifecycleDeletionProposed,
		},
	}

	var patched bool
	mockClient := mockclient.NewMockClient(t)
	mockClient.EXPECT().Get(mock.Anything, req.NamespacedName, mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Run(func(_ context.Context, _ types.NamespacedName, obj client.Object, _ ...client.GetOption) {
			*obj.(*porchv1alpha2.PackageRevision) = *pr
		}).Return(nil)
	mockClient.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything).
		Run(func(_ context.Context, obj client.Object, _ client.Patch, _ ...client.PatchOption) {
			patched = true
			assert.NotContains(t, obj.GetFinalizers(), porchv1alpha2.PackageRevisionFinalizer)
		}).Return(nil)
	// updateLatestRevisionLabels is called after finalizer removal
	mockClient.EXPECT().List(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevisionList"), mock.Anything, mock.Anything).Return(nil)

	mockCache := mockrepository.NewMockContentCache(t)
	mockCache.EXPECT().DeletePackage(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)

	r := newTestReconciler(mockClient, mockCache)
	result, err := r.Reconcile(ctx, req)

	assert.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, result)
	assert.True(t, patched, "finalizer should have been removed via Patch")
}

func TestReconcileDeletionRemoveFinalizerPatchFails(t *testing.T) {
	ctx := t.Context()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-pr", Namespace: "default"}}

	now := metav1.Now()
	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "test-pr",
			Namespace:         "default",
			DeletionTimestamp: &now,
			Finalizers:        []string{porchv1alpha2.PackageRevisionFinalizer},
		},
		Spec: porchv1alpha2.PackageRevisionSpec{
			Lifecycle: porchv1alpha2.PackageRevisionLifecycleDeletionProposed,
		},
	}

	mockClient := mockclient.NewMockClient(t)
	mockClient.EXPECT().Get(mock.Anything, req.NamespacedName, mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Run(func(_ context.Context, _ types.NamespacedName, obj client.Object, _ ...client.GetOption) {
			*obj.(*porchv1alpha2.PackageRevision) = *pr
		}).Return(nil)
	// Label recompute runs before finalizer removal; no siblings, so no patches.
	mockClient.EXPECT().List(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevisionList"), mock.Anything, mock.Anything).Return(nil)
	// The finalizer-removal patch fails.
	mockClient.EXPECT().Patch(mock.Anything, mock.Anything, mock.Anything).Return(errors.New("conflict"))

	mockCache := mockrepository.NewMockContentCache(t)
	mockCache.EXPECT().DeletePackage(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)

	r := newTestReconciler(mockClient, mockCache)
	_, err := r.Reconcile(ctx, req)

	assert.Error(t, err)
	assert.Contains(t, err.Error(), "failed to remove finalizer")
}

func TestReconcileDeletionProposedNoFinalizer(t *testing.T) {
	ctx := t.Context()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-pr", Namespace: "default"}}

	now := metav1.Now()
	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "test-pr",
			Namespace:         "default",
			DeletionTimestamp: &now,
			Finalizers:        []string{}, // already removed
		},
		Spec: porchv1alpha2.PackageRevisionSpec{
			Lifecycle: porchv1alpha2.PackageRevisionLifecycleDeletionProposed,
		},
	}

	mockClient := mockclient.NewMockClient(t)
	mockClient.EXPECT().Get(mock.Anything, req.NamespacedName, mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Run(func(_ context.Context, _ types.NamespacedName, obj client.Object, _ ...client.GetOption) {
			*obj.(*porchv1alpha2.PackageRevision) = *pr
		}).Return(nil)
	// No Patch expected — finalizer already absent.

	// updateLatestRevisionLabels is called after finalizer removal
	mockClient.EXPECT().List(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevisionList"), mock.Anything, mock.Anything).Return(nil)

	mockCache := mockrepository.NewMockContentCache(t)
	mockCache.EXPECT().DeletePackage(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)

	r := newTestReconciler(mockClient, mockCache)
	result, err := r.Reconcile(ctx, req)

	assert.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, result)
}

func TestReconcileDeletionGitCleanupFailsBlocksFinalizer(t *testing.T) {
	ctx := t.Context()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-pr", Namespace: "default"}}

	now := metav1.Now()
	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "test-pr",
			Namespace:         "default",
			DeletionTimestamp: &now,
			Finalizers:        []string{porchv1alpha2.PackageRevisionFinalizer},
		},
		Spec: porchv1alpha2.PackageRevisionSpec{
			Lifecycle: porchv1alpha2.PackageRevisionLifecycleDeletionProposed,
		},
	}

	mockClient := mockclient.NewMockClient(t)
	mockClient.EXPECT().Get(mock.Anything, req.NamespacedName, mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Run(func(_ context.Context, _ types.NamespacedName, obj client.Object, _ ...client.GetOption) {
			*obj.(*porchv1alpha2.PackageRevision) = *pr
		}).Return(nil)
	// No Patch expected — git cleanup fails so finalizer must NOT be removed.

	mockCache := mockrepository.NewMockContentCache(t)
	mockCache.EXPECT().DeletePackage(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(errors.New("git push failed"))

	r := newTestReconciler(mockClient, mockCache)
	_, err := r.Reconcile(ctx, req)

	assert.Error(t, err)
	assert.Contains(t, err.Error(), "failed to delete package from git")
}

func TestReconcileDeletionGitCleanupFailsBestEffortForPublishedRepoGone(t *testing.T) {
	ctx := t.Context()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-pr", Namespace: "default"}}

	now := metav1.Now()
	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "test-pr",
			Namespace:         "default",
			DeletionTimestamp: &now,
			Finalizers:        []string{porchv1alpha2.PackageRevisionFinalizer},
		},
		Spec: porchv1alpha2.PackageRevisionSpec{
			Lifecycle:      porchv1alpha2.PackageRevisionLifecyclePublished,
			RepositoryName: "deleted-repo",
		},
	}

	var patched bool
	mockClient := mockclient.NewMockClient(t)
	mockClient.EXPECT().Get(mock.Anything, req.NamespacedName, mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Run(func(_ context.Context, _ types.NamespacedName, obj client.Object, _ ...client.GetOption) {
			*obj.(*porchv1alpha2.PackageRevision) = *pr
		}).Return(nil)
	mockClient.EXPECT().Get(mock.Anything, types.NamespacedName{Namespace: "default", Name: "deleted-repo"}, mock.AnythingOfType("*v1alpha1.Repository")).
		Return(apierrors.NewNotFound(schema.GroupResource{}, "deleted-repo"))
	mockClient.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything).
		Run(func(_ context.Context, obj client.Object, _ client.Patch, _ ...client.PatchOption) {
			patched = true
			assert.NotContains(t, obj.GetFinalizers(), porchv1alpha2.PackageRevisionFinalizer)
		}).Return(nil)

	mockCache := mockrepository.NewMockContentCache(t)
	// Git cleanup fails, but since repo is gone this is best-effort — finalizer should still be removed.
	mockCache.EXPECT().DeletePackage(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(errors.New("repo not in cache"))

	r := newTestReconciler(mockClient, mockCache)
	result, err := r.Reconcile(ctx, req)

	assert.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, result)
	assert.True(t, patched, "finalizer should be removed even when best-effort git cleanup fails")
}

func TestReconcileDeletionAllowedForProposed(t *testing.T) {
	ctx := t.Context()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-pr", Namespace: "default"}}

	now := metav1.Now()
	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "test-pr",
			Namespace:         "default",
			DeletionTimestamp: &now,
			Finalizers:        []string{porchv1alpha2.PackageRevisionFinalizer},
		},
		Spec: porchv1alpha2.PackageRevisionSpec{
			Lifecycle: porchv1alpha2.PackageRevisionLifecycleProposed,
		},
	}

	var patched bool
	mockClient := mockclient.NewMockClient(t)
	mockClient.EXPECT().Get(mock.Anything, req.NamespacedName, mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Run(func(_ context.Context, _ types.NamespacedName, obj client.Object, _ ...client.GetOption) {
			*obj.(*porchv1alpha2.PackageRevision) = *pr
		}).Return(nil)
	mockClient.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything).
		Run(func(_ context.Context, obj client.Object, _ client.Patch, _ ...client.PatchOption) {
			patched = true
			assert.NotContains(t, obj.GetFinalizers(), porchv1alpha2.PackageRevisionFinalizer)
		}).Return(nil)
	mockClient.EXPECT().List(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevisionList"), mock.Anything, mock.Anything).Return(nil)

	mockCache := mockrepository.NewMockContentCache(t)
	mockCache.EXPECT().DeletePackage(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)

	r := newTestReconciler(mockClient, mockCache)
	result, err := r.Reconcile(ctx, req)

	assert.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, result)
	assert.True(t, patched, "finalizer should have been removed for Proposed package")
}

func TestReconcileDeletionPassesCorrectRepoKey(t *testing.T) {
	ctx := t.Context()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-pr", Namespace: "my-ns"}}

	now := metav1.Now()
	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "test-pr",
			Namespace:         "my-ns",
			DeletionTimestamp: &now,
			Finalizers:        []string{porchv1alpha2.PackageRevisionFinalizer},
		},
		Spec: porchv1alpha2.PackageRevisionSpec{
			Lifecycle:      porchv1alpha2.PackageRevisionLifecycleDeletionProposed,
			RepositoryName: "my-repo",
			PackageName:    "my-pkg",
			WorkspaceName:  "ws-v1",
		},
	}

	mockClient := mockclient.NewMockClient(t)
	mockClient.EXPECT().Get(mock.Anything, req.NamespacedName, mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Run(func(_ context.Context, _ types.NamespacedName, obj client.Object, _ ...client.GetOption) {
			*obj.(*porchv1alpha2.PackageRevision) = *pr
		}).Return(nil)
	mockClient.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything).Return(nil)
	mockClient.EXPECT().List(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevisionList"), mock.Anything, mock.Anything).Return(nil)

	mockCache := mockrepository.NewMockContentCache(t)
	mockCache.EXPECT().DeletePackage(mock.Anything,
		key.RepositoryKey{Namespace: "my-ns", Name: "my-repo"},
		"my-pkg", "ws-v1",
	).Return(nil)

	r := newTestReconciler(mockClient, mockCache)
	result, err := r.Reconcile(ctx, req)

	assert.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, result)
}

func TestReconcileDeletionPRAlreadyGoneOnPatch(t *testing.T) {
	ctx := t.Context()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-pr", Namespace: "default"}}

	now := metav1.Now()
	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "test-pr",
			Namespace:         "default",
			DeletionTimestamp: &now,
			Finalizers:        []string{porchv1alpha2.PackageRevisionFinalizer},
		},
		Spec: porchv1alpha2.PackageRevisionSpec{
			Lifecycle: porchv1alpha2.PackageRevisionLifecycleDeletionProposed,
		},
	}

	mockClient := mockclient.NewMockClient(t)
	mockClient.EXPECT().Get(mock.Anything, req.NamespacedName, mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Run(func(_ context.Context, _ types.NamespacedName, obj client.Object, _ ...client.GetOption) {
			*obj.(*porchv1alpha2.PackageRevision) = *pr
		}).Return(nil)
	// PR disappeared between DeletePackage and Patch — NotFound should be silently ignored.
	mockClient.EXPECT().Patch(mock.Anything, mock.Anything, mock.Anything).
		Return(apierrors.NewNotFound(schema.GroupResource{}, "test-pr"))

	// updateLatestRevisionLabels is called after finalizer removal
	mockClient.EXPECT().List(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevisionList"), mock.Anything, mock.Anything).Return(nil)

	mockCache := mockrepository.NewMockContentCache(t)
	mockCache.EXPECT().DeletePackage(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)

	r := newTestReconciler(mockClient, mockCache)
	result, err := r.Reconcile(ctx, req)

	assert.NoError(t, err, "NotFound on Patch should be silently ignored")
	assert.Equal(t, ctrl.Result{}, result)
}

func TestReconcileDeletionPublishedTransientAPIError(t *testing.T) {
	ctx := t.Context()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-pr", Namespace: "default"}}

	now := metav1.Now()
	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "test-pr",
			Namespace:         "default",
			DeletionTimestamp: &now,
			Finalizers:        []string{porchv1alpha2.PackageRevisionFinalizer},
		},
		Spec: porchv1alpha2.PackageRevisionSpec{
			Lifecycle:      porchv1alpha2.PackageRevisionLifecyclePublished,
			RepositoryName: "my-repo",
		},
	}

	mockClient := mockclient.NewMockClient(t)
	mockClient.EXPECT().Get(mock.Anything, req.NamespacedName, mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Run(func(_ context.Context, _ types.NamespacedName, obj client.Object, _ ...client.GetOption) {
			*obj.(*porchv1alpha2.PackageRevision) = *pr
		}).Return(nil)
	// Repo lookup returns a transient error — should NOT fall into best-effort path.
	mockClient.EXPECT().Get(mock.Anything, types.NamespacedName{Namespace: "default", Name: "my-repo"}, mock.AnythingOfType("*v1alpha1.Repository")).
		Return(errors.New("api server timeout"))
	// No Patch, no DeletePackage — error should propagate.

	r := newTestReconciler(mockClient, mockrepository.NewMockContentCache(t))
	_, err := r.Reconcile(ctx, req)

	assert.Error(t, err)
	assert.Contains(t, err.Error(), "failed to check owner repository")
}

func TestReconcileDeletionGitPackageNotFoundIsNoop(t *testing.T) {
	ctx := t.Context()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-pr", Namespace: "default"}}

	now := metav1.Now()
	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "test-pr",
			Namespace:         "default",
			DeletionTimestamp: &now,
			Finalizers:        []string{porchv1alpha2.PackageRevisionFinalizer},
		},
		Spec: porchv1alpha2.PackageRevisionSpec{
			Lifecycle: porchv1alpha2.PackageRevisionLifecycleDraft,
		},
	}

	var patched bool
	mockClient := mockclient.NewMockClient(t)
	mockClient.EXPECT().Get(mock.Anything, req.NamespacedName, mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Run(func(_ context.Context, _ types.NamespacedName, obj client.Object, _ ...client.GetOption) {
			*obj.(*porchv1alpha2.PackageRevision) = *pr
		}).Return(nil)
	mockClient.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything).
		Run(func(_ context.Context, obj client.Object, _ client.Patch, _ ...client.PatchOption) {
			patched = true
			assert.NotContains(t, obj.GetFinalizers(), porchv1alpha2.PackageRevisionFinalizer)
		}).Return(nil)
	mockClient.EXPECT().List(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevisionList"), mock.Anything, mock.Anything).Return(nil)

	mockCache := mockrepository.NewMockContentCache(t)
	// Package never existed in git — "not found" should be treated as success.
	mockCache.EXPECT().DeletePackage(mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Return(errors.New("package revision /  not found in repository default/"))

	r := newTestReconciler(mockClient, mockCache)
	result, err := r.Reconcile(ctx, req)

	assert.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, result)
	assert.True(t, patched, "finalizer should be removed when package doesn't exist in git")
}

func TestReconcileOwnerRefAlreadySet(t *testing.T) {
	ctx := t.Context()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-pr", Namespace: "default"}}

	controller := true
	blockOwnerDeletion := true
	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-pr",
			Namespace:  "default",
			Finalizers: []string{porchv1alpha2.PackageRevisionFinalizer},
			Labels: map[string]string{
				porchv1alpha2.RepositoryLabelKey:       "my-repo",
				porchv1alpha2.LatestPackageRevisionKey: "false",
			},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion:         configapi.GroupVersion.Identifier(),
				Kind:               configapi.TypeRepository.Kind,
				Name:               "my-repo",
				UID:                "repo-uid-123",
				Controller:         &controller,
				BlockOwnerDeletion: &blockOwnerDeletion,
			}},
		},
		Spec: porchv1alpha2.PackageRevisionSpec{RepositoryName: "my-repo"},
	}

	mockClient := mockclient.NewMockClient(t)
	mockClient.EXPECT().Get(mock.Anything, req.NamespacedName, mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Run(func(_ context.Context, _ types.NamespacedName, obj client.Object, _ ...client.GetOption) {
			*obj.(*porchv1alpha2.PackageRevision) = *pr
		}).Return(nil)
	// No Patch, no repo Get — finalizer, ownerRef, repository label, and
	// latest-revision label already present.

	r := newTestReconciler(mockClient, mockrepository.NewMockContentCache(t))
	result, err := r.Reconcile(ctx, req)

	assert.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, result)
}

func TestReconcileOwnerRefIncompleteGetsUpdated(t *testing.T) {
	ctx := t.Context()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-pr", Namespace: "default"}}

	// Seed an ownerRef with matching Kind/Name/UID but nil boolean pointers.
	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-pr",
			Namespace:  "default",
			Finalizers: []string{porchv1alpha2.PackageRevisionFinalizer},
			Labels:     map[string]string{porchv1alpha2.RepositoryLabelKey: "my-repo"},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: configapi.GroupVersion.Identifier(),
				Kind:       configapi.TypeRepository.Kind,
				Name:       "my-repo",
				UID:        "repo-uid-123",
				// Controller and BlockOwnerDeletion intentionally nil
			}},
		},
		Spec: porchv1alpha2.PackageRevisionSpec{RepositoryName: "my-repo"},
	}

	repo := &configapi.Repository{
		ObjectMeta: metav1.ObjectMeta{Name: "my-repo", Namespace: "default", UID: "repo-uid-123"},
	}

	mockClient := mockclient.NewMockClient(t)
	mockClient.EXPECT().Get(mock.Anything, req.NamespacedName, mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Run(func(_ context.Context, _ types.NamespacedName, obj client.Object, _ ...client.GetOption) {
			*obj.(*porchv1alpha2.PackageRevision) = *pr
		}).Return(nil)
	mockClient.EXPECT().Get(mock.Anything, types.NamespacedName{Namespace: "default", Name: "my-repo"}, mock.AnythingOfType("*v1alpha1.Repository")).
		Run(func(_ context.Context, _ types.NamespacedName, obj client.Object, _ ...client.GetOption) {
			*obj.(*configapi.Repository) = *repo
		}).Return(nil)
	mockClient.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything).
		Run(func(_ context.Context, obj client.Object, _ client.Patch, _ ...client.PatchOption) {
			patched := obj.(*porchv1alpha2.PackageRevision)
			require.Len(t, patched.OwnerReferences, 1)
			ref := patched.OwnerReferences[0]
			assert.Equal(t, "my-repo", ref.Name)
			assert.Equal(t, types.UID("repo-uid-123"), ref.UID)
			assert.Equal(t, configapi.TypeRepository.Kind, ref.Kind)
			require.NotNil(t, ref.Controller, "Controller should be set after self-healing")
			assert.True(t, *ref.Controller)
			require.NotNil(t, ref.BlockOwnerDeletion, "BlockOwnerDeletion should be set after self-healing")
			assert.True(t, *ref.BlockOwnerDeletion)
		}).Return(nil)

	r := newTestReconciler(mockClient, mockrepository.NewMockContentCache(t))
	result, err := r.Reconcile(ctx, req)

	assert.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, result)
}

func TestReconcileOwnerRefWrongAPIVersionGetsUpdated(t *testing.T) {
	ctx := t.Context()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-pr", Namespace: "default"}}

	controller := true
	blockOwnerDeletion := true
	// Seed an ownerRef with correct Kind/Name/UID and booleans but wrong APIVersion.
	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-pr",
			Namespace:  "default",
			Finalizers: []string{porchv1alpha2.PackageRevisionFinalizer},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion:         "wrong.api/v1",
				Kind:               configapi.TypeRepository.Kind,
				Name:               "my-repo",
				UID:                "repo-uid-123",
				Controller:         &controller,
				BlockOwnerDeletion: &blockOwnerDeletion,
			}},
		},
		Spec: porchv1alpha2.PackageRevisionSpec{RepositoryName: "my-repo"},
	}

	repo := &configapi.Repository{
		ObjectMeta: metav1.ObjectMeta{Name: "my-repo", Namespace: "default", UID: "repo-uid-123"},
	}

	mockClient := mockclient.NewMockClient(t)
	mockClient.EXPECT().Get(mock.Anything, req.NamespacedName, mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Run(func(_ context.Context, _ types.NamespacedName, obj client.Object, _ ...client.GetOption) {
			*obj.(*porchv1alpha2.PackageRevision) = *pr
		}).Return(nil)
	mockClient.EXPECT().Get(mock.Anything, types.NamespacedName{Namespace: "default", Name: "my-repo"}, mock.AnythingOfType("*v1alpha1.Repository")).
		Run(func(_ context.Context, _ types.NamespacedName, obj client.Object, _ ...client.GetOption) {
			*obj.(*configapi.Repository) = *repo
		}).Return(nil)
	mockClient.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything).
		Run(func(_ context.Context, obj client.Object, _ client.Patch, _ ...client.PatchOption) {
			patched := obj.(*porchv1alpha2.PackageRevision)
			require.Len(t, patched.OwnerReferences, 1)
			ref := patched.OwnerReferences[0]
			assert.Equal(t, configapi.GroupVersion.Identifier(), ref.APIVersion, "APIVersion should be corrected")
			assert.Equal(t, "my-repo", ref.Name)
			assert.Equal(t, types.UID("repo-uid-123"), ref.UID)
			require.NotNil(t, ref.Controller)
			assert.True(t, *ref.Controller)
			require.NotNil(t, ref.BlockOwnerDeletion)
			assert.True(t, *ref.BlockOwnerDeletion)
		}).Return(nil)

	r := newTestReconciler(mockClient, mockrepository.NewMockContentCache(t))
	result, err := r.Reconcile(ctx, req)

	assert.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, result)
}

func TestReconcileOwnerRefEmptyUIDGetsUpdated(t *testing.T) {
	ctx := t.Context()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-pr", Namespace: "default"}}

	controller := true
	blockOwnerDeletion := true
	// Seed an ownerRef with correct Kind/Name/APIVersion and booleans but empty UID.
	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-pr",
			Namespace:  "default",
			Finalizers: []string{porchv1alpha2.PackageRevisionFinalizer},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion:         configapi.GroupVersion.Identifier(),
				Kind:               configapi.TypeRepository.Kind,
				Name:               "my-repo",
				UID:                "",
				Controller:         &controller,
				BlockOwnerDeletion: &blockOwnerDeletion,
			}},
		},
		Spec: porchv1alpha2.PackageRevisionSpec{RepositoryName: "my-repo"},
	}

	repo := &configapi.Repository{
		ObjectMeta: metav1.ObjectMeta{Name: "my-repo", Namespace: "default", UID: "repo-uid-123"},
	}

	mockClient := mockclient.NewMockClient(t)
	mockClient.EXPECT().Get(mock.Anything, req.NamespacedName, mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Run(func(_ context.Context, _ types.NamespacedName, obj client.Object, _ ...client.GetOption) {
			*obj.(*porchv1alpha2.PackageRevision) = *pr
		}).Return(nil)
	mockClient.EXPECT().Get(mock.Anything, types.NamespacedName{Namespace: "default", Name: "my-repo"}, mock.AnythingOfType("*v1alpha1.Repository")).
		Run(func(_ context.Context, _ types.NamespacedName, obj client.Object, _ ...client.GetOption) {
			*obj.(*configapi.Repository) = *repo
		}).Return(nil)
	mockClient.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything).
		Run(func(_ context.Context, obj client.Object, _ client.Patch, _ ...client.PatchOption) {
			patched := obj.(*porchv1alpha2.PackageRevision)
			require.Len(t, patched.OwnerReferences, 1)
			ref := patched.OwnerReferences[0]
			assert.Equal(t, configapi.GroupVersion.Identifier(), ref.APIVersion)
			assert.Equal(t, "my-repo", ref.Name)
			assert.Equal(t, types.UID("repo-uid-123"), ref.UID, "UID should be populated after self-healing")
			require.NotNil(t, ref.Controller)
			assert.True(t, *ref.Controller)
			require.NotNil(t, ref.BlockOwnerDeletion)
			assert.True(t, *ref.BlockOwnerDeletion)
		}).Return(nil)

	r := newTestReconciler(mockClient, mockrepository.NewMockContentCache(t))
	result, err := r.Reconcile(ctx, req)

	assert.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, result)
}

func TestReconcileOwnerRefRepoLookupFails(t *testing.T) {
	ctx := t.Context()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-pr", Namespace: "default"}}

	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default"},
		Spec:       porchv1alpha2.PackageRevisionSpec{RepositoryName: "missing-repo"},
	}

	mockClient := mockclient.NewMockClient(t)
	mockClient.EXPECT().Get(mock.Anything, req.NamespacedName, mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Run(func(_ context.Context, _ types.NamespacedName, obj client.Object, _ ...client.GetOption) {
			*obj.(*porchv1alpha2.PackageRevision) = *pr
		}).Return(nil)
	mockClient.EXPECT().Get(mock.Anything, types.NamespacedName{Namespace: "default", Name: "missing-repo"}, mock.AnythingOfType("*v1alpha1.Repository")).
		Return(apierrors.NewNotFound(schema.GroupResource{}, "missing-repo"))
	// Finalizer still needs to be added even if ownerRef lookup fails.
	mockClient.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything).
		Run(func(_ context.Context, obj client.Object, _ client.Patch, _ ...client.PatchOption) {
			pr := obj.(*porchv1alpha2.PackageRevision)
			assert.Contains(t, pr.GetFinalizers(), porchv1alpha2.PackageRevisionFinalizer)
			assert.Empty(t, pr.OwnerReferences, "ownerRef should not be set when repo lookup fails")
		}).Return(nil)

	r := newTestReconciler(mockClient, mockrepository.NewMockContentCache(t))
	result, err := r.Reconcile(ctx, req)

	assert.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, result)
}

func TestReconcileEmptyLifecycle(t *testing.T) {
	ctx := t.Context()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-pr", Namespace: "default"}}

	controller := true
	blockOwnerDeletion := true
	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-pr", Namespace: "default",
			Finalizers: []string{porchv1alpha2.PackageRevisionFinalizer},
			Labels: map[string]string{
				porchv1alpha2.RepositoryLabelKey:       "my-repo",
				porchv1alpha2.LatestPackageRevisionKey: "false",
			},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion:         configapi.GroupVersion.Identifier(),
				Kind:               configapi.TypeRepository.Kind,
				Name:               "my-repo",
				UID:                "repo-uid",
				Controller:         &controller,
				BlockOwnerDeletion: &blockOwnerDeletion,
			}},
		},
		Spec: porchv1alpha2.PackageRevisionSpec{RepositoryName: "my-repo"},
	}

	mockClient := mockclient.NewMockClient(t)
	mockClient.EXPECT().Get(mock.Anything, req.NamespacedName, mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Run(func(_ context.Context, _ types.NamespacedName, obj client.Object, _ ...client.GetOption) {
			*obj.(*porchv1alpha2.PackageRevision) = *pr
		}).Return(nil)

	r := newTestReconciler(mockClient, mockrepository.NewMockContentCache(t))
	result, err := r.Reconcile(ctx, req)

	assert.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, result)
}

// TestReconcileBackfillsLatestRevisionLabel verifies the self-healing invariant:
// a draft that is missing the latest-revision label (e.g. because the one-shot
// label patch during source execution failed when the reconcile was cancelled
// under load) gets the default "false" backfilled at the top of Reconcile.
func TestReconcileBackfillsLatestRevisionLabel(t *testing.T) {
	ctx := t.Context()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-pr", Namespace: "default"}}

	controller := true
	blockOwnerDeletion := true
	// Already created (CreationSource set) and rendered, with an empty lifecycle so
	// Reconcile returns right after the ensure* label steps — isolating the backfill.
	// Only the repository label is present; latest-revision is missing.
	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-pr",
			Namespace:  "default",
			Finalizers: []string{porchv1alpha2.PackageRevisionFinalizer},
			Labels:     map[string]string{porchv1alpha2.RepositoryLabelKey: "my-repo"},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion:         configapi.GroupVersion.Identifier(),
				Kind:               configapi.TypeRepository.Kind,
				Name:               "my-repo",
				UID:                "repo-uid",
				Controller:         &controller,
				BlockOwnerDeletion: &blockOwnerDeletion,
			}},
		},
		Spec: porchv1alpha2.PackageRevisionSpec{RepositoryName: "my-repo"},
	}

	mockClient := mockclient.NewMockClient(t)
	mockClient.EXPECT().Get(mock.Anything, req.NamespacedName, mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Run(func(_ context.Context, _ types.NamespacedName, obj client.Object, _ ...client.GetOption) {
			*obj.(*porchv1alpha2.PackageRevision) = *pr
		}).Return(nil)

	// Expect exactly one merge Patch that backfills latest-revision="false".
	var patched bool
	mockClient.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything).
		Run(func(_ context.Context, obj client.Object, _ client.Patch, _ ...client.PatchOption) {
			patched = true
			assert.Equal(t, "false", obj.(*porchv1alpha2.PackageRevision).Labels[porchv1alpha2.LatestPackageRevisionKey])
		}).Return(nil).Once()

	r := newTestReconciler(mockClient, mockrepository.NewMockContentCache(t))
	result, err := r.Reconcile(ctx, req)

	assert.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, result)
	assert.True(t, patched, "Reconcile must backfill the missing latest-revision label")
}

// TestReconcileBackfillLabelErrorRequeues verifies that if the latest-revision
// backfill patch fails, Reconcile returns the error so the work queue retries,
// rather than proceeding and leaving the label permanently missing.
func TestReconcileBackfillLabelErrorRequeues(t *testing.T) {
	ctx := t.Context()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-pr", Namespace: "default"}}

	controller := true
	blockOwnerDeletion := true
	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-pr",
			Namespace:  "default",
			Finalizers: []string{porchv1alpha2.PackageRevisionFinalizer},
			Labels:     map[string]string{porchv1alpha2.RepositoryLabelKey: "my-repo"},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion:         configapi.GroupVersion.Identifier(),
				Kind:               configapi.TypeRepository.Kind,
				Name:               "my-repo",
				UID:                "repo-uid",
				Controller:         &controller,
				BlockOwnerDeletion: &blockOwnerDeletion,
			}},
		},
		Spec: porchv1alpha2.PackageRevisionSpec{RepositoryName: "my-repo"},
	}

	mockClient := mockclient.NewMockClient(t)
	mockClient.EXPECT().Get(mock.Anything, req.NamespacedName, mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Run(func(_ context.Context, _ types.NamespacedName, obj client.Object, _ ...client.GetOption) {
			*obj.(*porchv1alpha2.PackageRevision) = *pr
		}).Return(nil)
	mockClient.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything).
		Return(assert.AnError).Once()

	r := newTestReconciler(mockClient, mockrepository.NewMockContentCache(t))
	_, err := r.Reconcile(ctx, req)

	assert.Error(t, err)
}

// TestCreateMainPackageRevisionDoesNotStompDeletionProposed verifies that when
// the main CR already exists and is NOT Published (e.g. a user ran
// propose-delete → DeletionProposed), createMainPackageRevision leaves it
// entirely alone: no Create, no spec Patch, no status Patch. This matches
// v1alpha1, where createMainPackageRevision only creates when absent and never
// rewrites an existing main's lifecycle.
func TestCreateMainPackageRevisionDoesNotStompDeletionProposed(t *testing.T) {
	ctx := context.Background()
	repoKey := key.RepositoryKey{Namespace: "default", Name: "my-repo"}

	publishedPR := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default"},
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "my-pkg",
			RepositoryName: "my-repo",
			WorkspaceName:  "ws-1",
			Lifecycle:      porchv1alpha2.PackageRevisionLifecyclePublished,
		},
	}

	mainContent := mockMainContent(t)

	mockCache := mockrepository.NewMockContentCache(t)
	mockCache.EXPECT().GetMainPackageContent(mock.Anything, repoKey, "my-pkg", "ws-1").Return(mainContent, nil)

	mockClient := mockclient.NewMockClient(t)
	// Repository ownerRef lookup (best-effort, NotFound is fine).
	mockClient.EXPECT().Get(mock.Anything, types.NamespacedName{Namespace: "default", Name: "my-repo"}, mock.AnythingOfType("*v1alpha1.Repository")).
		Return(apierrors.NewNotFound(schema.GroupResource{}, "my-repo")).Maybe()

	// Existing main CR is DeletionProposed.
	mainNN := types.NamespacedName{Namespace: "default", Name: "my-repo.my-pkg.main"}
	existingMain := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: mainNN.Name, Namespace: "default"},
		Spec:       porchv1alpha2.PackageRevisionSpec{Lifecycle: porchv1alpha2.PackageRevisionLifecycleDeletionProposed},
	}
	mockClient.EXPECT().Get(mock.Anything, mainNN, mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Run(func(_ context.Context, _ types.NamespacedName, obj client.Object, _ ...client.GetOption) {
			*obj.(*porchv1alpha2.PackageRevision) = *existingMain
		}).Return(nil)

	// No Create, no Patch, no Status() expectations — the main CR must be untouched.
	// Any such call would be an unexpected mock call and fail the test.

	r := newTestReconciler(mockClient, mockCache)
	err := r.createMainPackageRevision(ctx, publishedPR, repoKey)
	assert.NoError(t, err)
}

// TestCreateMainPackageRevisionRefreshesWhenPublished verifies that when the main
// CR exists and is Published, its HEAD-tracking status is refreshed AND its
// spec.packageMetadata/readinessGates are refreshed to track the latest published
// revision (mirroring v1alpha1) — but spec.lifecycle is never rewritten and no
// Create happens.
func TestCreateMainPackageRevisionRefreshesWhenPublished(t *testing.T) {
	ctx := context.Background()
	repoKey := key.RepositoryKey{Namespace: "default", Name: "my-repo"}

	publishedPR := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default"},
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "my-pkg",
			RepositoryName: "my-repo",
			WorkspaceName:  "ws-1",
			Lifecycle:      porchv1alpha2.PackageRevisionLifecyclePublished,
			PackageMetadata: &porchv1alpha2.PackageMetadata{
				Labels: map[string]string{"env": "prod"},
			},
			ReadinessGates: []porchv1alpha2.ReadinessGate{{ConditionType: "Ready"}},
		},
	}

	mainContent := mockMainContent(t)

	mockCache := mockrepository.NewMockContentCache(t)
	mockCache.EXPECT().GetMainPackageContent(mock.Anything, repoKey, "my-pkg", "ws-1").Return(mainContent, nil)

	mockClient := mockclient.NewMockClient(t)
	mockClient.EXPECT().Get(mock.Anything, types.NamespacedName{Namespace: "default", Name: "my-repo"}, mock.AnythingOfType("*v1alpha1.Repository")).
		Return(apierrors.NewNotFound(schema.GroupResource{}, "my-repo")).Maybe()

	mainNN := types.NamespacedName{Namespace: "default", Name: "my-repo.my-pkg.main"}
	existingMain := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: mainNN.Name, Namespace: "default"},
		Spec:       porchv1alpha2.PackageRevisionSpec{Lifecycle: porchv1alpha2.PackageRevisionLifecyclePublished},
	}
	mockClient.EXPECT().Get(mock.Anything, mainNN, mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Run(func(_ context.Context, _ types.NamespacedName, obj client.Object, _ ...client.GetOption) {
			*obj.(*porchv1alpha2.PackageRevision) = *existingMain
		}).Return(nil)

	// A spec Patch (metadata/readinessGates) is expected — but it must NOT set
	// spec.lifecycle (user-owned). No Create.
	var specApplied *porchv1alpha2.PackageRevision
	mockClient.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"),
		client.Apply, client.FieldOwner(fieldManagerPRControllerMainMeta), client.ForceOwnership).
		Run(func(_ context.Context, obj client.Object, _ client.Patch, _ ...client.PatchOption) {
			specApplied = obj.(*porchv1alpha2.PackageRevision)
		}).Return(nil)

	// Status Patch for HEAD-tracking fields.
	var statusApplied *porchv1alpha2.PackageRevision
	mockStatusWriter := mockclient.NewMockSubResourceWriter(t)
	mockStatusWriter.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything, mock.Anything, mock.Anything).
		Run(func(_ context.Context, obj client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) {
			statusApplied = obj.(*porchv1alpha2.PackageRevision)
		}).Return(nil)
	mockClient.EXPECT().Status().Return(mockStatusWriter)

	r := newTestReconciler(mockClient, mockCache)
	err := r.createMainPackageRevision(ctx, publishedPR, repoKey)
	assert.NoError(t, err)

	if assert.NotNil(t, specApplied, "spec metadata should be refreshed for a Published main") {
		assert.Equal(t, "my-repo.my-pkg.main", specApplied.Name)
		// Metadata/readinessGates tracked from the published revision.
		assert.NotNil(t, specApplied.Spec.PackageMetadata)
		assert.Equal(t, "prod", specApplied.Spec.PackageMetadata.Labels["env"])
		assert.Len(t, specApplied.Spec.ReadinessGates, 1)
		// spec.lifecycle must NOT be set in the metadata apply (user-owned).
		assert.Empty(t, specApplied.Spec.Lifecycle)
	}
	if assert.NotNil(t, statusApplied, "status should be refreshed for a Published main") {
		assert.Equal(t, "my-repo.my-pkg.main", statusApplied.Name)
		assert.Equal(t, -1, statusApplied.Status.Revision)
		assert.Empty(t, statusApplied.Spec.Lifecycle)
	}
}

// fakeDraftSlim is a simple test double for PackageRevisionDraftSlim.
type fakeDraftSlim struct {
	resources map[string]string
	commitMsg string
	lifecycle string
	updateErr error
}

func (f *fakeDraftSlim) Key() key.PackageRevisionKey {
	return key.PackageRevisionKey{}
}

func (f *fakeDraftSlim) UpdateResources(_ context.Context, resources map[string]string, commitMsg string) error {
	if f.updateErr != nil {
		return f.updateErr
	}
	f.resources = resources
	f.commitMsg = commitMsg
	return nil
}

func (f *fakeDraftSlim) UpdateLifecycle(_ context.Context, lifecycle string) error {
	f.lifecycle = lifecycle
	return nil
}

func TestReconcileNoSource(t *testing.T) {
	// PR with no Source and no CreationSource — discovered from git by repo controller.
	// Should skip source execution and go straight to lifecycle.
	ctx := t.Context()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-pr", Namespace: "default"}}

	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: readyObjectMeta("test-pr", "default", "my-repo"),
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "my-pkg",
			RepositoryName: "my-repo",
			WorkspaceName:  "ws-1",
			Lifecycle:      porchv1alpha2.PackageRevisionLifecycleDraft,
			// No Source — git-discovered package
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

	mockCache := mockrepository.NewMockContentCache(t)
	// No CreateNewDraft expected
	mockCache.EXPECT().GetPackageContent(mock.Anything, mock.Anything, "my-pkg", "ws-1").Return(mockContent, nil)

	mockStatusWriter := mockclient.NewMockSubResourceWriter(t)
	mockStatusWriter.EXPECT().Patch(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)
	mockClient.EXPECT().Status().Return(mockStatusWriter)

	r := newTestReconciler(mockClient, mockCache)
	result, err := r.Reconcile(ctx, req)

	assert.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, result)
}

var testRepoKey = key.RepositoryKey{Namespace: "default", Name: "my-repo"}

// TestCreateMainPackageRevision_CreateNew tests creating a new main PackageRevision.
func TestCreateMainPackageRevision_CreateNew(t *testing.T) {
	ctx := context.Background()
	repoKey := key.RepositoryKey{Namespace: "default", Name: "my-repo"}

	publishedPR := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "pub-pr", Namespace: "default"},
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "my-pkg",
			RepositoryName: "my-repo",
			WorkspaceName:  "main",
		},
	}

	repo := &configapi.Repository{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "my-repo",
			Namespace: "default",
			UID:       "repo-uid-456",
		},
		Spec: configapi.RepositorySpec{
			Deployment: true,
		},
	}

	mockClient := mockclient.NewMockClient(t)
	mockCache := mockrepository.NewMockContentCache(t)

	// Mock GetMainPackageContent
	mainContent := mockMainContent(t)
	mockCache.EXPECT().GetMainPackageContent(mock.Anything, repoKey, "my-pkg", "main").
		Return(mainContent, nil)

	// Mock Repository Get
	mockClient.EXPECT().Get(mock.Anything, types.NamespacedName{Namespace: "default", Name: "my-repo"},
		mock.AnythingOfType("*v1alpha1.Repository")).
		Run(func(_ context.Context, _ types.NamespacedName, obj client.Object, _ ...client.GetOption) {
			*obj.(*configapi.Repository) = *repo
		}).Return(nil)

	// Mock Create (main PR doesn't exist yet)
	mockClient.EXPECT().Get(mock.Anything, mock.MatchedBy(func(nn types.NamespacedName) bool {
		return nn.Namespace == "default" && nn.Name == "my-repo.my-pkg.main"
	}), mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Return(apierrors.NewNotFound(schema.GroupResource{}, "not-found"))

	// Mock Create call
	mockClient.EXPECT().Create(mock.Anything, mock.MatchedBy(func(obj client.Object) bool {
		pr, ok := obj.(*porchv1alpha2.PackageRevision)
		if !ok {
			return false
		}
		return pr.Spec.Lifecycle == porchv1alpha2.PackageRevisionLifecyclePublished &&
			pr.Spec.WorkspaceName == "main" &&
			pr.Spec.PackageName == "my-pkg"
	})).Return(nil)

	// Mock Status patch
	mockStatusWriter := mockclient.NewMockSubResourceWriter(t)
	mockStatusWriter.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"),
		client.Apply, client.FieldOwner(fieldManagerPRControllerMain), client.ForceOwnership).
		Return(nil)
	mockClient.EXPECT().Status().Return(mockStatusWriter)

	r := &PackageRevisionReconciler{
		Client:       mockClient,
		ContentCache: mockCache,
	}

	err := r.createMainPackageRevision(ctx, publishedPR, repoKey)
	assert.NoError(t, err)
}

// TestCreateMainPackageRevision_AlreadyExists tests skipping when main PR already exists.
func TestCreateMainPackageRevision_AlreadyExists(t *testing.T) {
	ctx := context.Background()
	repoKey := key.RepositoryKey{Namespace: "default", Name: "my-repo"}

	publishedPR := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "pub-pr", Namespace: "default"},
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "my-pkg",
			RepositoryName: "my-repo",
			WorkspaceName:  "main",
		},
	}

	repo := &configapi.Repository{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "my-repo",
			Namespace: "default",
			UID:       "repo-uid-789",
		},
	}

	existingMain := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "my-repo.my-pkg.main",
			Namespace: "default",
		},
		Spec: porchv1alpha2.PackageRevisionSpec{
			Lifecycle: porchv1alpha2.PackageRevisionLifecyclePublished,
		},
	}

	mockClient := mockclient.NewMockClient(t)
	mockCache := mockrepository.NewMockContentCache(t)

	// Mock GetMainPackageContent
	mainContent := mockMainContent(t)
	mockCache.EXPECT().GetMainPackageContent(mock.Anything, repoKey, "my-pkg", "main").
		Return(mainContent, nil)

	// Mock Repository Get
	mockClient.EXPECT().Get(mock.Anything, types.NamespacedName{Namespace: "default", Name: "my-repo"},
		mock.AnythingOfType("*v1alpha1.Repository")).
		Run(func(_ context.Context, _ types.NamespacedName, obj client.Object, _ ...client.GetOption) {
			*obj.(*configapi.Repository) = *repo
		}).Return(nil)

	// Mock Get (main PR exists and is Published)
	mockClient.EXPECT().Get(mock.Anything, mock.MatchedBy(func(nn types.NamespacedName) bool {
		return nn.Namespace == "default" && nn.Name == "my-repo.my-pkg.main"
	}), mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Run(func(_ context.Context, _ types.NamespacedName, obj client.Object, _ ...client.GetOption) {
			*obj.(*porchv1alpha2.PackageRevision) = *existingMain
		}).Return(nil)

	// Mock spec-metadata patch (refresh tracks latest published revision's metadata).
	mockClient.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"),
		client.Apply, client.FieldOwner(fieldManagerPRControllerMainMeta), client.ForceOwnership).
		Return(nil)

	// Mock Status patch (refresh)
	mockStatusWriter := mockclient.NewMockSubResourceWriter(t)
	mockStatusWriter.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"),
		client.Apply, client.FieldOwner(fieldManagerPRControllerMain), client.ForceOwnership).
		Return(nil)
	mockClient.EXPECT().Status().Return(mockStatusWriter)

	r := &PackageRevisionReconciler{
		Client:       mockClient,
		ContentCache: mockCache,
	}

	err := r.createMainPackageRevision(ctx, publishedPR, repoKey)
	assert.NoError(t, err)
}

// TestCreateMainPackageRevision_ExistingButDeleting tests leaving untouched when main PR is being deleted.
func TestCreateMainPackageRevision_ExistingButDeleting(t *testing.T) {
	ctx := context.Background()
	repoKey := key.RepositoryKey{Namespace: "default", Name: "my-repo"}

	publishedPR := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "pub-pr", Namespace: "default"},
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "my-pkg",
			RepositoryName: "my-repo",
			WorkspaceName:  "main",
		},
	}

	repo := &configapi.Repository{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "my-repo",
			Namespace: "default",
			UID:       "repo-uid-999",
		},
	}

	now := metav1.Now()
	existingMain := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "my-repo.my-pkg.main",
			Namespace:         "default",
			DeletionTimestamp: &now,
		},
		Spec: porchv1alpha2.PackageRevisionSpec{
			Lifecycle: porchv1alpha2.PackageRevisionLifecyclePublished,
		},
	}

	mockClient := mockclient.NewMockClient(t)
	mockCache := mockrepository.NewMockContentCache(t)

	// Mock GetMainPackageContent
	mainContent := mockMainContent(t)
	mockCache.EXPECT().GetMainPackageContent(mock.Anything, repoKey, "my-pkg", "main").
		Return(mainContent, nil)

	// Mock Repository Get
	mockClient.EXPECT().Get(mock.Anything, types.NamespacedName{Namespace: "default", Name: "my-repo"},
		mock.AnythingOfType("*v1alpha1.Repository")).
		Run(func(_ context.Context, _ types.NamespacedName, obj client.Object, _ ...client.GetOption) {
			*obj.(*configapi.Repository) = *repo
		}).Return(nil)

	// Mock Get (main PR exists but is being deleted)
	mockClient.EXPECT().Get(mock.Anything, mock.MatchedBy(func(nn types.NamespacedName) bool {
		return nn.Namespace == "default" && nn.Name == "my-repo.my-pkg.main"
	}), mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Run(func(_ context.Context, _ types.NamespacedName, obj client.Object, _ ...client.GetOption) {
			*obj.(*porchv1alpha2.PackageRevision) = *existingMain
		}).Return(nil)

	// No status patch expected when being deleted

	r := &PackageRevisionReconciler{
		Client:       mockClient,
		ContentCache: mockCache,
	}

	err := r.createMainPackageRevision(ctx, publishedPR, repoKey)
	assert.NoError(t, err)
}

// TestCreateMainPackageRevision_GetMainContentError tests error from GetMainPackageContent.
func TestCreateMainPackageRevision_GetMainContentError(t *testing.T) {
	ctx := context.Background()
	repoKey := key.RepositoryKey{Namespace: "default", Name: "my-repo"}

	publishedPR := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "pub-pr", Namespace: "default"},
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "my-pkg",
			RepositoryName: "my-repo",
		},
	}

	mockClient := mockclient.NewMockClient(t)
	mockCache := mockrepository.NewMockContentCache(t)

	// Mock GetMainPackageContent to return error
	mockCache.EXPECT().GetMainPackageContent(mock.Anything, repoKey, "my-pkg", mock.Anything).
		Return(nil, errors.New("content cache error"))

	r := &PackageRevisionReconciler{
		Client:       mockClient,
		ContentCache: mockCache,
	}

	err := r.createMainPackageRevision(ctx, publishedPR, repoKey)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "content cache error")
}

// TestPatchMainStatus tests updating main PR status fields.
func TestPatchMainStatus(t *testing.T) {
	ctx := context.Background()
	namespace := "default"
	name := "main-pr"
	commitTime := time.Now()
	commitAuthor := "author@example.com"

	upstreamLock := kptfilev1.Locator{
		Type: kptfilev1.GitOrigin,
		Git:  &kptfilev1.GitLock{Repo: "https://github.com/example/repo", Ref: "v1.0"},
	}
	selfLock := kptfilev1.Locator{
		Type: kptfilev1.GitOrigin,
		Git:  &kptfilev1.GitLock{Repo: ".", Ref: "abc123"},
	}

	mockClient := mockclient.NewMockClient(t)
	mockStatusWriter := mockclient.NewMockSubResourceWriter(t)
	mockStatusWriter.EXPECT().Patch(mock.Anything,
		mock.MatchedBy(func(obj client.Object) bool {
			pr, ok := obj.(*porchv1alpha2.PackageRevision)
			if !ok {
				return false
			}
			return pr.Name == name && pr.Namespace == namespace &&
				pr.Status.Revision == -1 &&
				pr.Status.PublishedBy == commitAuthor &&
				pr.Status.Deployment == true &&
				pr.Status.ResourcesSizeBytes == 1024
		}),
		client.Apply,
		client.FieldOwner(fieldManagerPRControllerMain),
		client.ForceOwnership,
	).Return(nil)
	mockClient.EXPECT().Status().Return(mockStatusWriter)

	r := &PackageRevisionReconciler{Client: mockClient}

	err := r.patchMainStatus(ctx, namespace, name, -1, commitAuthor, commitTime,
		upstreamLock, selfLock, true, 1024)
	assert.NoError(t, err)
}

// TestPatchMainStatus_NoCommitTime tests status patch with zero commit time.
func TestPatchMainStatus_NoCommitTime(t *testing.T) {
	ctx := context.Background()
	namespace := "default"
	name := "main-pr"

	mockClient := mockclient.NewMockClient(t)
	mockStatusWriter := mockclient.NewMockSubResourceWriter(t)
	mockStatusWriter.EXPECT().Patch(mock.Anything,
		mock.MatchedBy(func(obj client.Object) bool {
			pr, ok := obj.(*porchv1alpha2.PackageRevision)
			if !ok {
				return false
			}
			// PublishedAt should be nil when commitTime is zero
			return pr.Status.PublishedAt == nil
		}),
		client.Apply,
		client.FieldOwner(fieldManagerPRControllerMain),
		client.ForceOwnership,
	).Return(nil)
	mockClient.EXPECT().Status().Return(mockStatusWriter)

	r := &PackageRevisionReconciler{Client: mockClient}

	// Pass zero time
	err := r.patchMainStatus(ctx, namespace, name, -1, "author@example.com", time.Time{},
		kptfilev1.Locator{}, kptfilev1.Locator{}, false, 0)
	assert.NoError(t, err)
}

// TestPatchMainStatus_PatchError tests error from status patch.
func TestPatchMainStatus_PatchError(t *testing.T) {
	ctx := context.Background()

	mockClient := mockclient.NewMockClient(t)
	mockStatusWriter := mockclient.NewMockSubResourceWriter(t)
	mockStatusWriter.EXPECT().Patch(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Return(errors.New("patch failed"))
	mockClient.EXPECT().Status().Return(mockStatusWriter)

	r := &PackageRevisionReconciler{Client: mockClient}

	err := r.patchMainStatus(ctx, "default", "main-pr", -1, "author", time.Now(),
		kptfilev1.Locator{}, kptfilev1.Locator{}, false, 0)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "patch failed")
}
