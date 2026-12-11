package packagerevision

import (
	"context"
	"testing"

	"github.com/kptdev/porch/api/porch/key"
	porchv1alpha2 "github.com/kptdev/porch/api/porch/v1alpha2"
	mockclient "github.com/kptdev/porch/test/mockery/mocks/external/sigs.k8s.io/controller-runtime/pkg/client"
	mockrepository "github.com/kptdev/porch/test/mockery/mocks/porch/pkg/repository"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestGetUpgradeFromSource(t *testing.T) {
	r := &PackageRevisionReconciler{}
	pr := &porchv1alpha2.PackageRevision{
		Spec: porchv1alpha2.PackageRevisionSpec{
			Source: &porchv1alpha2.PackageSource{
				Upgrade: &porchv1alpha2.PackageUpgradeSpec{
					OldUpstream: porchv1alpha2.PackageRevisionRef{Name: "upstream.pkg.v1"},
					NewUpstream: porchv1alpha2.PackageRevisionRef{Name: "upstream.pkg.v2"},
				},
			},
		},
	}

	result := r.getUpgrade(pr)
	assert.Equal(t, "upstream.pkg.v1", result.OldUpstream.Name)
	assert.Equal(t, "upstream.pkg.v2", result.NewUpstream.Name)
}

func TestGetUpgradeFromSubpackageOperation(t *testing.T) {
	r := &PackageRevisionReconciler{}
	pr := &porchv1alpha2.PackageRevision{
		Spec: porchv1alpha2.PackageRevisionSpec{
			Source: &porchv1alpha2.PackageSource{
				Upgrade: &porchv1alpha2.PackageUpgradeSpec{
					OldUpstream: porchv1alpha2.PackageRevisionRef{Name: "source-old"},
					NewUpstream: porchv1alpha2.PackageRevisionRef{Name: "source-new"},
				},
			},
			SubpackageOperation: &porchv1alpha2.SubpackageOperation{
				SubpackageDir: "my-subpkg",
				Upgrade: &porchv1alpha2.PackageUpgradeSpec{
					OldUpstream: porchv1alpha2.PackageRevisionRef{Name: "subpkg-old"},
					NewUpstream: porchv1alpha2.PackageRevisionRef{Name: "subpkg-new"},
				},
			},
		},
	}

	result := r.getUpgrade(pr)
	assert.Equal(t, "subpkg-old", result.OldUpstream.Name)
	assert.Equal(t, "subpkg-new", result.NewUpstream.Name)
}

func TestGetUpgradeFromSubpackageWithoutCreationSource(t *testing.T) {
	// SubpackageOperation.Upgrade takes precedence regardless of CreationSource.
	r := &PackageRevisionReconciler{}
	pr := &porchv1alpha2.PackageRevision{
		Spec: porchv1alpha2.PackageRevisionSpec{
			Source: &porchv1alpha2.PackageSource{
				Upgrade: &porchv1alpha2.PackageUpgradeSpec{
					OldUpstream: porchv1alpha2.PackageRevisionRef{Name: "source-old"},
					NewUpstream: porchv1alpha2.PackageRevisionRef{Name: "source-new"},
				},
			},
			SubpackageOperation: &porchv1alpha2.SubpackageOperation{
				SubpackageDir: "my-subpkg",
				Upgrade: &porchv1alpha2.PackageUpgradeSpec{
					OldUpstream: porchv1alpha2.PackageRevisionRef{Name: "subpkg-old"},
					NewUpstream: porchv1alpha2.PackageRevisionRef{Name: "subpkg-new"},
				},
			},
		},
	}

	result := r.getUpgrade(pr)
	assert.Equal(t, "subpkg-old", result.OldUpstream.Name)
}

func TestGetPackageRevisionForUpgradeSource(t *testing.T) {
	mc := mockclient.NewMockClient(t)
	mc.EXPECT().Get(mock.Anything, client.ObjectKey{Namespace: "default", Name: "downstream.pkg.v1"}, &porchv1alpha2.PackageRevision{}).
		RunAndReturn(func(_ context.Context, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
			obj.(*porchv1alpha2.PackageRevision).Spec.Lifecycle = porchv1alpha2.PackageRevisionLifecyclePublished
			return nil
		})

	r := &PackageRevisionReconciler{Client: mc}
	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default"},
		Spec: porchv1alpha2.PackageRevisionSpec{
			Source: &porchv1alpha2.PackageSource{
				Upgrade: &porchv1alpha2.PackageUpgradeSpec{
					CurrentPackage: porchv1alpha2.PackageRevisionRef{Name: "downstream.pkg.v1"},
				},
			},
		},
	}

	result, err := r.getPackageRevisionForUpgrade(context.Background(), pr)
	require.NoError(t, err)
	assert.Equal(t, porchv1alpha2.PackageRevisionLifecyclePublished, result.Spec.Lifecycle)
}

func TestGetPackageRevisionForUpgradeSubpackage(t *testing.T) {
	mc := mockclient.NewMockClient(t)
	mc.EXPECT().Get(mock.Anything, client.ObjectKey{Namespace: "default", Name: "local.pkg.ws"}, &porchv1alpha2.PackageRevision{}).
		RunAndReturn(func(_ context.Context, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
			obj.(*porchv1alpha2.PackageRevision).Spec.Lifecycle = porchv1alpha2.PackageRevisionLifecycleDraft
			return nil
		})

	r := &PackageRevisionReconciler{Client: mc}
	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default"},
		Spec: porchv1alpha2.PackageRevisionSpec{
			Source: &porchv1alpha2.PackageSource{
				Upgrade: &porchv1alpha2.PackageUpgradeSpec{
					CurrentPackage: porchv1alpha2.PackageRevisionRef{Name: "should-not-use"},
				},
			},
			SubpackageOperation: &porchv1alpha2.SubpackageOperation{
				SubpackageDir: "my-subpkg",
				Upgrade: &porchv1alpha2.PackageUpgradeSpec{
					CurrentPackage: porchv1alpha2.PackageRevisionRef{Name: "local.pkg.ws"},
				},
			},
		},
	}

	result, err := r.getPackageRevisionForUpgrade(context.Background(), pr)
	require.NoError(t, err)
	assert.Equal(t, porchv1alpha2.PackageRevisionLifecycleDraft, result.Spec.Lifecycle)
}

func TestGetPackageResourcesForUpgradeSourcePath(t *testing.T) {
	ctx := context.Background()

	mockContent := mockrepository.NewMockPackageContent(t)
	mockContent.EXPECT().GetResourceContents(ctx).Return(map[string]string{
		"Kptfile":    "kptfile-content",
		"local.yaml": "local-content",
	}, nil)

	mockCache := mockrepository.NewMockPackageContentAccess(t)
	mockCache.EXPECT().GetPackageContent(ctx, key.RepositoryKey{Namespace: "default", Name: "my-repo"}, "my-pkg", "v1").Return(mockContent, nil)

	r := &PackageRevisionReconciler{ContentAccess: mockCache}
	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default"},
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "my-pkg",
			RepositoryName: "my-repo",
			WorkspaceName:  "v1",
		},
	}

	resources, err := r.getPackageResourcesForUpgrade(ctx, pr, "")
	require.NoError(t, err)
	assert.Equal(t, "kptfile-content", resources["Kptfile"])
	assert.Equal(t, "local-content", resources["local.yaml"])
}

func TestGetPackageResourcesForUpgradeSubpackagePath(t *testing.T) {
	ctx := context.Background()

	mockContent := mockrepository.NewMockPackageContent(t)
	mockContent.EXPECT().GetResourceContents(ctx).Return(map[string]string{
		"Kptfile":                 "parent-kptfile",
		"parent.yaml":             "parent-resource",
		"my-subpkg/Kptfile":       "subpkg-kptfile",
		"my-subpkg/resource.yaml": "subpkg-resource",
	}, nil)

	mockCache := mockrepository.NewMockPackageContentAccess(t)
	mockCache.EXPECT().GetPackageContent(ctx, key.RepositoryKey{Namespace: "default", Name: "my-repo"}, "my-pkg", "v1").Return(mockContent, nil)

	r := &PackageRevisionReconciler{ContentAccess: mockCache}
	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default"},
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "my-pkg",
			RepositoryName: "my-repo",
			WorkspaceName:  "v1",
		},
	}

	resources, err := r.getPackageResourcesForUpgrade(ctx, pr, "my-subpkg")
	require.NoError(t, err)
	assert.Equal(t, "subpkg-kptfile", resources["Kptfile"])
	assert.Equal(t, "subpkg-resource", resources["resource.yaml"])
	assert.NotContains(t, resources, "parent.yaml")
}

// TestGetPackageResourcesForUpgradeSubpackageDirFromOperationNotCurrentPR verifies that
// the subpackage dir is taken from the operation being reconciled, not from the currentPR.
// A completed SubpackageOperation remains in spec; a subsequent whole-package spec.source.upgrade
// must not extract only the subpackage's resources.
func TestGetPackageResourcesForUpgradeSubpackageDirFromOperationNotCurrentPR(t *testing.T) {
	ctx := context.Background()

	// currentPR has a completed SubpackageOperation still in spec.
	// Its resources contain both the parent and the subpackage.
	mockContent := mockrepository.NewMockPackageContent(t)
	mockContent.EXPECT().GetResourceContents(ctx).Return(map[string]string{
		"Kptfile":                 "parent-kptfile",
		"parent.yaml":             "parent-resource",
		"my-subpkg/Kptfile":       "subpkg-kptfile",
		"my-subpkg/resource.yaml": "subpkg-resource",
	}, nil)

	mockCache := mockrepository.NewMockPackageContentAccess(t)
	mockCache.EXPECT().GetPackageContent(ctx, key.RepositoryKey{Namespace: "default", Name: "my-repo"}, "my-pkg", "v1").Return(mockContent, nil)

	r := &PackageRevisionReconciler{ContentAccess: mockCache}
	currentPR := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default"},
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "my-pkg",
			RepositoryName: "my-repo",
			WorkspaceName:  "v1",
			// Completed subpackage operation still present in spec.
			SubpackageOperation: &porchv1alpha2.SubpackageOperation{
				SubpackageDir: "my-subpkg",
				Upgrade:       &porchv1alpha2.PackageUpgradeSpec{},
			},
		},
	}

	// The operation being reconciled is a whole-package upgrade (subpackageDir == "").
	resources, err := r.getPackageResourcesForUpgrade(ctx, currentPR, "")
	require.NoError(t, err)
	// Must return the full package, not just the subpackage.
	assert.Equal(t, "parent-kptfile", resources["Kptfile"])
	assert.Equal(t, "parent-resource", resources["parent.yaml"])
	assert.Equal(t, "subpkg-kptfile", resources["my-subpkg/Kptfile"])
}

func TestGetPackageResourcesForUpgradeSubpackageNotFound(t *testing.T) {
	ctx := context.Background()

	mockContent := mockrepository.NewMockPackageContent(t)
	mockContent.EXPECT().GetResourceContents(ctx).Return(map[string]string{
		"Kptfile":     "parent-kptfile",
		"parent.yaml": "parent-resource",
	}, nil)

	mockCache := mockrepository.NewMockPackageContentAccess(t)
	mockCache.EXPECT().GetPackageContent(ctx, key.RepositoryKey{Namespace: "default", Name: "my-repo"}, "my-pkg", "v1").Return(mockContent, nil)

	r := &PackageRevisionReconciler{ContentAccess: mockCache}
	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default"},
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "my-pkg",
			RepositoryName: "my-repo",
			WorkspaceName:  "v1",
		},
	}

	_, err := r.getPackageResourcesForUpgrade(ctx, pr, "nonexistent-subpkg")
	assert.ErrorContains(t, err, "not found in package")
}

func TestGetPackageResourcesForUpgradeSubpackageMissingKptfile(t *testing.T) {
	ctx := context.Background()

	mockContent := mockrepository.NewMockPackageContent(t)
	mockContent.EXPECT().GetResourceContents(ctx).Return(map[string]string{
		"my-subpkg/resource.yaml": "content", // subpackage dir exists but no Kptfile
	}, nil)

	mockCache := mockrepository.NewMockPackageContentAccess(t)
	mockCache.EXPECT().GetPackageContent(ctx, key.RepositoryKey{Namespace: "default", Name: "my-repo"}, "my-pkg", "v1").Return(mockContent, nil)

	r := &PackageRevisionReconciler{ContentAccess: mockCache}
	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default"},
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "my-pkg",
			RepositoryName: "my-repo",
			WorkspaceName:  "v1",
		},
	}

	_, err := r.getPackageResourcesForUpgrade(ctx, pr, "my-subpkg")
	assert.ErrorContains(t, err, "missing Kptfile")
}

func TestGetDraftPackageRevisionNotDraftError(t *testing.T) {
	mc := mockclient.NewMockClient(t)
	mc.EXPECT().Get(mock.Anything, client.ObjectKey{Namespace: "default", Name: "pub.pkg.v1"}, &porchv1alpha2.PackageRevision{}).
		RunAndReturn(func(_ context.Context, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
			obj.(*porchv1alpha2.PackageRevision).Spec.Lifecycle = porchv1alpha2.PackageRevisionLifecyclePublished
			return nil
		})

	r := &PackageRevisionReconciler{Client: mc}
	_, err := r.getDraftPackageRevision(context.Background(), "default", "pub.pkg.v1")
	assert.ErrorContains(t, err, "must be a draft")
}

func TestGetPackageContentAndResourcesGetResourcesError(t *testing.T) {
	ctx := context.Background()

	mockContent := mockrepository.NewMockPackageContent(t)
	mockContent.EXPECT().GetResourceContents(ctx).Return(nil, assert.AnError)

	mockCache := mockrepository.NewMockPackageContentAccess(t)
	mockCache.EXPECT().GetPackageContent(ctx, key.RepositoryKey{Namespace: "default", Name: "my-repo"}, "my-pkg", "v1").Return(mockContent, nil)

	r := &PackageRevisionReconciler{ContentAccess: mockCache}
	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default"},
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName: "my-pkg", RepositoryName: "my-repo", WorkspaceName: "v1",
		},
	}

	_, _, err := r.getPackageContentAndResources(ctx, pr)
	assert.Error(t, err)
}

func upgradeUpstreamPR(name, repo, pkg string) *porchv1alpha2.PackageRevision {
	return &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec:       porchv1alpha2.PackageRevisionSpec{RepositoryName: repo, PackageName: pkg},
	}
}

func TestValidateUpgradeUpstreams(t *testing.T) {
	oldPR := upgradeUpstreamPR("upstream.pkg.v1", "upstream", "pkg")

	tests := []struct {
		name    string
		upgrade *porchv1alpha2.PackageUpgradeSpec
		newPR   *porchv1alpha2.PackageRevision
		wantErr string
	}{
		{
			name:    "same package",
			upgrade: &porchv1alpha2.PackageUpgradeSpec{},
			newPR:   upgradeUpstreamPR("upstream.pkg.v2", "upstream", "pkg"),
		},
		{
			name:    "different package",
			upgrade: &porchv1alpha2.PackageUpgradeSpec{},
			newPR:   upgradeUpstreamPR("upstream.other.v2", "upstream", "other"),
			wantErr: "not a revision of the same package",
		},
		{
			name:    "different repository",
			upgrade: &porchv1alpha2.PackageUpgradeSpec{},
			newPR:   upgradeUpstreamPR("other.pkg.v2", "other", "pkg"),
			wantErr: "not a revision of the same package",
		},
		{
			name:    "force upgrade skips the check",
			upgrade: &porchv1alpha2.PackageUpgradeSpec{ForceUpgrade: true},
			newPR:   upgradeUpstreamPR("upstream.other.v2", "upstream", "other"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateUpgradeUpstreams(tt.upgrade, oldPR, tt.newPR)
			if tt.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			assert.ErrorContains(t, err, tt.wantErr)
		})
	}
}

// expectUpgradeGet makes the mock client return a package revision with the given spec details.
func expectUpgradeGet(mc *mockclient.MockClient, name, repo, pkg, ws string, lifecycle porchv1alpha2.PackageRevisionLifecycle) {
	mc.EXPECT().Get(mock.Anything, client.ObjectKey{Namespace: "default", Name: name}, &porchv1alpha2.PackageRevision{}).
		RunAndReturn(func(_ context.Context, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
			pr := obj.(*porchv1alpha2.PackageRevision)
			pr.Namespace = "default"
			pr.Spec.RepositoryName = repo
			pr.Spec.PackageName = pkg
			pr.Spec.WorkspaceName = ws
			pr.Spec.Lifecycle = lifecycle
			return nil
		})
}

// The content cache is left nil on purpose: if upgradePackage skipped the
// upstream validation it would go on to read package content and panic.
func TestUpgradePackageRejectsMismatchedUpstreams(t *testing.T) {
	published := porchv1alpha2.PackageRevisionLifecyclePublished
	upgrade := &porchv1alpha2.PackageUpgradeSpec{
		OldUpstream:    porchv1alpha2.PackageRevisionRef{Name: "upstream.pkg.v1"},
		NewUpstream:    porchv1alpha2.PackageRevisionRef{Name: "upstream.other.v2"},
		CurrentPackage: porchv1alpha2.PackageRevisionRef{Name: "downstream.pkg.v1"},
	}

	t.Run("source upgrade", func(t *testing.T) {
		mc := mockclient.NewMockClient(t)
		expectUpgradeGet(mc, "upstream.pkg.v1", "upstream", "pkg", "v1", published)
		expectUpgradeGet(mc, "upstream.other.v2", "upstream", "other", "v2", published)
		expectUpgradeGet(mc, "downstream.pkg.v1", "downstream", "pkg", "v1", published)
		r := &PackageRevisionReconciler{Client: mc}

		pr := &porchv1alpha2.PackageRevision{
			ObjectMeta: metav1.ObjectMeta{Name: "downstream.pkg.v2", Namespace: "default"},
			Spec: porchv1alpha2.PackageRevisionSpec{
				PackageName:    "pkg",
				RepositoryName: "downstream",
				Source:         &porchv1alpha2.PackageSource{Upgrade: upgrade},
			},
		}

		_, err := r.runSourceAction(context.Background(), pr)
		assert.ErrorContains(t, err, "not a revision of the same package")
	})

	t.Run("subpackage upgrade", func(t *testing.T) {
		mc := mockclient.NewMockClient(t)
		expectUpgradeGet(mc, "upstream.pkg.v1", "upstream", "pkg", "v1", published)
		expectUpgradeGet(mc, "upstream.other.v2", "upstream", "other", "v2", published)
		expectUpgradeGet(mc, "downstream.pkg.v1", "downstream", "pkg", "v1", porchv1alpha2.PackageRevisionLifecycleDraft)
		r := &PackageRevisionReconciler{Client: mc}

		pr := &porchv1alpha2.PackageRevision{
			ObjectMeta: metav1.ObjectMeta{Name: "downstream.pkg.v2", Namespace: "default"},
			Spec: porchv1alpha2.PackageRevisionSpec{
				PackageName:         "pkg",
				RepositoryName:      "downstream",
				SubpackageOperation: &porchv1alpha2.SubpackageOperation{SubpackageDir: "sub", Upgrade: upgrade},
			},
		}

		_, err := r.upgradePackage(context.Background(), pr)
		assert.ErrorContains(t, err, "not a revision of the same package")
	})
}

func TestUpgradeKptfileName(t *testing.T) {
	pr := &porchv1alpha2.PackageRevision{
		Spec: porchv1alpha2.PackageRevisionSpec{PackageName: "pkg"},
	}
	name, err := upgradeKptfileName(pr)
	require.NoError(t, err)
	assert.Equal(t, "pkg", name)

	pr.Spec.SubpackageOperation = &porchv1alpha2.SubpackageOperation{
		SubpackageDir: "dir/sub",
		Upgrade:       &porchv1alpha2.PackageUpgradeSpec{},
	}
	name, err = upgradeKptfileName(pr)
	require.NoError(t, err)
	assert.Equal(t, "dir.sub", name)

	pr.Spec.SubpackageOperation.SubpackageDir = "../escape"
	_, err = upgradeKptfileName(pr)
	assert.Error(t, err)
}
