package packagerevision

import (
	"context"
	"fmt"
	"path"
	"strings"
	"testing"

	"github.com/kptdev/porch/api/porch/key"
	porchv1alpha2 "github.com/kptdev/porch/api/porch/v1alpha2"
	configapi "github.com/kptdev/porch/api/porchconfig/v1alpha1"
	mockclient "github.com/kptdev/porch/test/mockery/mocks/external/sigs.k8s.io/controller-runtime/pkg/client"
	mockrepository "github.com/kptdev/porch/test/mockery/mocks/porch/pkg/repository"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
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
			// currentPR was cloned from oldPR, so only the old/new comparison is under test.
			currentPR := &porchv1alpha2.PackageRevision{
				ObjectMeta: metav1.ObjectMeta{Name: "downstream.pkg.v1", Namespace: "default"},
				Spec: porchv1alpha2.PackageRevisionSpec{
					Source: &porchv1alpha2.PackageSource{CloneFrom: &porchv1alpha2.UpstreamPackage{
						UpstreamRef: &porchv1alpha2.PackageRevisionRef{Name: oldPR.Name},
					}},
				},
			}
			r := &PackageRevisionReconciler{}
			err := r.validateUpgradeUpstreams(context.Background(), tt.upgrade, oldPR, tt.newPR, currentPR)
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

// The cache serves only the current package, so skipping the upstream validation
// fails the test on an unexpected upstream read.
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
		cache := mockrepository.NewMockPackageContentAccess(t)
		expectPackageContent(t, cache, &porchv1alpha2.PackageRevision{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default"},
			Spec:       porchv1alpha2.PackageRevisionSpec{RepositoryName: "downstream", PackageName: "pkg", WorkspaceName: "v1"},
		}, map[string]string{"Kptfile": "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: pkg\n"})
		r := &PackageRevisionReconciler{Client: mc, ContentAccess: cache}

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
		// A subpackage upgrade's current package is the package revision being upgraded.
		subpackageUpgrade := *upgrade
		subpackageUpgrade.CurrentPackage = porchv1alpha2.PackageRevisionRef{Name: "downstream.pkg.v2"}

		mc := mockclient.NewMockClient(t)
		expectUpgradeGet(mc, "upstream.pkg.v1", "upstream", "pkg", "v1", published)
		expectUpgradeGet(mc, "upstream.other.v2", "upstream", "other", "v2", published)
		expectUpgradeGet(mc, "downstream.pkg.v2", "downstream", "pkg", "v2", porchv1alpha2.PackageRevisionLifecycleDraft)

		// The subpackage's resources are read before the upstreams are validated.
		// Nothing else may be read: the upstreams are rejected first.
		content := mockrepository.NewMockPackageContent(t)
		content.EXPECT().GetResourceContents(mock.Anything).Return(map[string]string{
			"sub/Kptfile": "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: sub\n",
		}, nil)
		cache := mockrepository.NewMockPackageContentAccess(t)
		cache.EXPECT().GetPackageContent(mock.Anything, key.RepositoryKey{Namespace: "default", Name: "downstream"}, "pkg", "v2").Return(content, nil)
		r := &PackageRevisionReconciler{Client: mc, ContentAccess: cache}

		pr := &porchv1alpha2.PackageRevision{
			ObjectMeta: metav1.ObjectMeta{Name: "downstream.pkg.v2", Namespace: "default"},
			Spec: porchv1alpha2.PackageRevisionSpec{
				PackageName:         "pkg",
				RepositoryName:      "downstream",
				SubpackageOperation: &porchv1alpha2.SubpackageOperation{SubpackageDir: "sub", Upgrade: &subpackageUpgrade},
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

func TestUpgradePackageValidatesUpstreamOrigin(t *testing.T) {
	pkgV1 := upstreamPR("upstream", "pkg", 1)
	pkgV2 := upstreamPR("upstream", "pkg", 2)
	otherV1 := upstreamPR("upstream", "other", 1)
	otherV2 := upstreamPR("upstream", "other", 2)
	otherRepoV1 := upstreamPR("other", "pkg", 1)
	otherRepoV2 := upstreamPR("other", "pkg", 2)
	nestedV1 := upstreamPR("upstream", "network/basens", 1)
	nestedV2 := upstreamPR("upstream", "network/basens", 2)
	nestedSiblingV1 := upstreamPR("upstream", "network/other", 1)
	// Old upstream whose own git location cannot be compared with the local package's.
	pkgV1NoSelfLock := upstreamPR("upstream", "pkg", 1)
	pkgV1NoSelfLock.Status.SelfLock = nil
	pkgV1NoRevision := upstreamPR("upstream", "pkg", 1)
	pkgV1NoRevision.Status.Revision = 0
	// Packages of a repository without a directory: the tag has no prefix.
	rootV1 := upstreamPR("upstream", "pkg", 1)
	rootV1.Status.SelfLock.Git.Ref = "pkg/v1"
	rootV2 := upstreamPR("upstream", "pkg", 2)
	rootV2.Status.SelfLock.Git.Ref = "pkg/v2"

	tests := []struct {
		name          string
		oldUpstream   *porchv1alpha2.PackageRevision
		newUpstream   *porchv1alpha2.PackageRevision
		force         bool
		currentSource *porchv1alpha2.PackageSource
		currentLock   *porchv1alpha2.Locator
		// repository is the old upstream's Repository spec; default: git, directory upstreamGitDir.
		repository *configapi.RepositorySpec
		// repositoryErr makes reading the old upstream's Repository fail.
		repositoryErr error
		// sources are package revisions looked up while walking the current package's source.
		sources []*porchv1alpha2.PackageRevision
		// deletedSources are package revisions looked up while walking the source that no longer exist.
		deletedSources []string
		// brokenSources are package revisions looked up while walking the source whose lookup fails.
		brokenSources []string
		wantErr       string
	}{
		{
			name:          "cloned from the old upstream",
			oldUpstream:   pkgV1,
			newUpstream:   pkgV2,
			currentSource: cloneSource(pkgV1),
		},
		{
			name:          "old upstream is another revision of the package cloned from",
			oldUpstream:   pkgV1,
			newUpstream:   pkgV2,
			currentSource: cloneSource(pkgV2),
			wantErr:       "does not match the actual (local) upstream package revision",
		},
		{
			name:          "old and new upstreams from a package that was not cloned from",
			oldUpstream:   otherV1,
			newUpstream:   otherV2,
			currentSource: cloneSource(pkgV1),
			wantErr:       "does not match the actual (local) upstream package revision",
		},
		{
			name:          "new upstream from another package",
			oldUpstream:   pkgV1,
			newUpstream:   otherV2,
			currentSource: cloneSource(pkgV1),
			wantErr:       "not a revision of the same package",
		},
		{
			name:          "new upstream from another repository",
			oldUpstream:   pkgV1,
			newUpstream:   otherRepoV2,
			currentSource: cloneSource(pkgV1),
			wantErr:       "not a revision of the same package",
		},
		{
			name:        "created by an earlier upgrade to the old upstream",
			oldUpstream: pkgV1,
			newUpstream: pkgV2,
			currentSource: &porchv1alpha2.PackageSource{Upgrade: &porchv1alpha2.PackageUpgradeSpec{
				OldUpstream:    porchv1alpha2.PackageRevisionRef{Name: "upstream.pkg.v0"},
				NewUpstream:    porchv1alpha2.PackageRevisionRef{Name: pkgV1.Name},
				CurrentPackage: porchv1alpha2.PackageRevisionRef{Name: "downstream.pkg.v0"},
			}},
		},
		{
			name:        "created by an earlier upgrade to another revision",
			oldUpstream: pkgV1,
			newUpstream: pkgV2,
			currentSource: &porchv1alpha2.PackageSource{Upgrade: &porchv1alpha2.PackageUpgradeSpec{
				OldUpstream:    porchv1alpha2.PackageRevisionRef{Name: pkgV1.Name},
				NewUpstream:    porchv1alpha2.PackageRevisionRef{Name: pkgV2.Name},
				CurrentPackage: porchv1alpha2.PackageRevisionRef{Name: "downstream.pkg.v0"},
			}},
			wantErr: "does not match the actual (local) upstream package revision",
		},
		{
			name:          "copied from a package cloned from the old upstream",
			oldUpstream:   pkgV1,
			newUpstream:   pkgV2,
			currentSource: copySource("downstream.pkg.v0"),
			sources:       []*porchv1alpha2.PackageRevision{downstreamPR("v0", cloneSource(pkgV1), lockOf(pkgV1))},
		},
		{
			name:          "copied twice from a package cloned from another revision",
			oldUpstream:   pkgV1,
			newUpstream:   pkgV2,
			currentSource: copySource("downstream.pkg.v0"),
			sources: []*porchv1alpha2.PackageRevision{
				downstreamPR("v0", copySource("downstream.pkg.vbase"), lockOf(pkgV2)),
				downstreamPR("vbase", cloneSource(pkgV2), lockOf(pkgV2)),
			},
			wantErr: "does not match the actual (local) upstream package revision",
		},
		{
			name:           "copy source deleted, upstream lock at the old upstream",
			oldUpstream:    pkgV1,
			newUpstream:    pkgV2,
			currentSource:  copySource("downstream.pkg.v0"),
			currentLock:    lockOf(pkgV1),
			deletedSources: []string{"downstream.pkg.v0"},
		},
		{
			name:           "copy source deleted, upstream lock in another repository",
			oldUpstream:    pkgV1,
			newUpstream:    pkgV2,
			currentSource:  copySource("downstream.pkg.v0"),
			currentLock:    lockOf(otherRepoV1),
			deletedSources: []string{"downstream.pkg.v0"},
			wantErr:        `does not match the actual (local) upstream repository "https://example.com/other"`,
		},
		{
			name:        "no source, upstream lock at the old upstream",
			oldUpstream: pkgV1,
			newUpstream: pkgV2,
			currentLock: lockOf(pkgV1),
		},
		{
			name:        "no source, upstream lock URL without .git suffix",
			oldUpstream: pkgV1,
			newUpstream: pkgV2,
			currentLock: lockWithRepo(pkgV1, strings.TrimSuffix(upstreamGitURL, ".git")),
		},
		{
			name:        "no source and no upstream lock",
			oldUpstream: pkgV1,
			newUpstream: pkgV2,
			wantErr:     "upstream source not found",
		},
		{
			name:          "initialized, no upstream lock",
			oldUpstream:   pkgV1,
			newUpstream:   pkgV2,
			currentSource: &porchv1alpha2.PackageSource{Init: &porchv1alpha2.PackageInitSpec{}},
			wantErr:       "upstream source not found",
		},
		{
			name:          "cloned from git, upstream lock at the old upstream",
			oldUpstream:   pkgV1,
			newUpstream:   pkgV2,
			currentSource: gitCloneSource(),
			currentLock:   rawLockOf(pkgV1),
		},
		{
			name:          "cloned from git, upstream lock at another revision",
			oldUpstream:   pkgV1,
			newUpstream:   pkgV2,
			currentSource: gitCloneSource(),
			currentLock:   rawLockOf(pkgV2),
			wantErr:       "does not match the actual (local) upstream revision (v2)",
		},
		{
			// The directory of a raw clone is the package's actual directory in the
			// cloned repository: root-level "pkg", tagged with a prefix, is not the
			// package "catalog/pkg" of the registered upstream.
			name:          "cloned from git, root-level package with a tag prefix",
			oldUpstream:   pkgV1,
			newUpstream:   pkgV2,
			currentSource: gitCloneSource(),
			currentLock:   lockOf(pkgV1),
			wantErr:       `does not match the actual (local) upstream package "pkg"`,
		},
		{
			name:          "copied from a git clone of a root-level package with a tag prefix",
			oldUpstream:   pkgV1,
			newUpstream:   pkgV2,
			currentSource: copySource("downstream.pkg.v0"),
			currentLock:   lockOf(pkgV1),
			sources:       []*porchv1alpha2.PackageRevision{downstreamPR("v0", gitCloneSource(), lockOf(pkgV1))},
			wantErr:       `does not match the actual (local) upstream package "pkg"`,
		},
		{
			name:          "copied from a git clone of the old upstream's package",
			oldUpstream:   pkgV1,
			newUpstream:   pkgV2,
			currentSource: copySource("downstream.pkg.v0"),
			currentLock:   rawLockOf(pkgV1),
			sources:       []*porchv1alpha2.PackageRevision{downstreamPR("v0", gitCloneSource(), rawLockOf(pkgV1))},
		},
		{
			// Without a source the lock cannot be told apart as a raw clone's or a
			// registered package's, so either reading of its location is accepted.
			name:        "no source, upstream lock at the old upstream's directory in the cloned repository",
			oldUpstream: pkgV1,
			newUpstream: pkgV2,
			currentLock: rawLockOf(pkgV1),
		},
		{
			name:        "no source, upstream lock at another package in the cloned repository",
			oldUpstream: pkgV1,
			newUpstream: pkgV2,
			currentLock: rawLockOf(otherV1),
			wantErr:     `does not match the actual (local) upstream package "catalog/other"`,
		},
		{
			name:        "repository without a directory",
			oldUpstream: rootV1,
			newUpstream: rootV2,
			currentLock: lockOf(rootV1),
			repository:  &configapi.RepositorySpec{Type: configapi.RepositoryTypeGit, Git: &configapi.GitRepository{Repo: upstreamGitURL}},
		},
		{
			name:        "nested package, upstream lock at the old upstream",
			oldUpstream: nestedV1,
			newUpstream: nestedV2,
			currentLock: lockOf(nestedV1),
		},
		{
			name:        "nested package, upstream lock at a sibling package",
			oldUpstream: nestedV1,
			newUpstream: nestedV2,
			currentLock: lockOf(nestedSiblingV1),
			wantErr:     `does not match the actual (local) upstream package "catalog/network/other"`,
		},
		{
			name:        "upstream lock with a ref not managed by Porch",
			oldUpstream: pkgV1,
			newUpstream: pkgV2,
			currentLock: &porchv1alpha2.Locator{Type: "git", Git: &porchv1alpha2.GitLock{
				Repo: upstreamGitURL, Directory: "pkg", Ref: "main",
			}},
			wantErr: "not managed by Porch",
		},
		{
			name:          "copy sources form a cycle",
			oldUpstream:   pkgV1,
			newUpstream:   pkgV2,
			currentSource: copySource("downstream.pkg.v0"),
			sources:       []*porchv1alpha2.PackageRevision{downstreamPR("v0", copySource("downstream.pkg.v1"), nil)},
			wantErr:       "cycle in the copy sources",
		},
		{
			name:          "copy source lookup fails",
			oldUpstream:   pkgV1,
			newUpstream:   pkgV2,
			currentSource: copySource("downstream.pkg.v0"),
			brokenSources: []string{"downstream.pkg.v0"},
			wantErr:       "failed to get copy source",
		},
		{
			name:        "old upstream has no git location",
			oldUpstream: pkgV1NoSelfLock,
			newUpstream: pkgV2,
			currentLock: lockOf(pkgV1),
			wantErr:     "has no git location to compare",
		},
		{
			name:        "old upstream has no revision",
			oldUpstream: pkgV1NoRevision,
			newUpstream: pkgV2,
			currentLock: lockOf(pkgV1),
			wantErr:     "has no revision",
		},
		{
			name:          "old upstream repository cannot be read",
			oldUpstream:   pkgV1,
			newUpstream:   pkgV2,
			currentLock:   lockOf(pkgV1),
			repositoryErr: assert.AnError,
			wantErr:       "failed to get repository",
		},
		{
			name:        "old upstream repository is not a git repository",
			oldUpstream: pkgV1,
			newUpstream: pkgV2,
			currentLock: lockOf(pkgV1),
			repository:  &configapi.RepositorySpec{Type: configapi.RepositoryTypeOCI},
			wantErr:     "is not a git repository",
		},
		{
			name:        "upstream lock without a repository",
			oldUpstream: pkgV1,
			newUpstream: pkgV2,
			currentLock: lockWithRepo(pkgV1, ""),
			wantErr:     "could not resolve git location",
		},
		{
			name:        "upstream lock with an invalid revision",
			oldUpstream: pkgV1,
			newUpstream: pkgV2,
			currentLock: &porchv1alpha2.Locator{Type: "git", Git: &porchv1alpha2.GitLock{
				Repo: upstreamGitURL, Directory: "pkg", Ref: path.Join(upstreamGitDir, "pkg", "vx"),
			}},
			wantErr: "has an invalid revision",
		},
		{
			name:          "force upgrade skips the validation",
			oldUpstream:   otherV1,
			newUpstream:   otherRepoV2,
			force:         true,
			currentSource: cloneSource(pkgV1),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			current := downstreamPR("v1", tt.currentSource, tt.currentLock)

			mc := mockclient.NewMockClient(t)
			expectGetPR(mc, tt.oldUpstream)
			expectGetPR(mc, tt.newUpstream)
			expectGetPR(mc, current)
			expectGetUpstreamRepository(mc, tt.oldUpstream, tt.repository, tt.repositoryErr)
			for _, source := range tt.sources {
				expectGetPR(mc, source)
			}
			for _, name := range tt.deletedSources {
				expectGetPRNotFound(mc, name)
			}
			for _, name := range tt.brokenSources {
				expectGetPRError(mc, name)
			}
			cache := mockrepository.NewMockPackageContentAccess(t)
			expectPackageContent(t, cache, current, map[string]string{
				"Kptfile": "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: pkg\n",
			})
			expectUpstreamContentUnreadable(cache)
			r := &PackageRevisionReconciler{Client: mc, ContentAccess: cache}

			pr := &porchv1alpha2.PackageRevision{
				ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "downstream.pkg.v2"},
				Spec: porchv1alpha2.PackageRevisionSpec{
					RepositoryName: "downstream",
					PackageName:    "pkg",
					WorkspaceName:  "v2",
					Lifecycle:      porchv1alpha2.PackageRevisionLifecycleDraft,
					Source: &porchv1alpha2.PackageSource{Upgrade: &porchv1alpha2.PackageUpgradeSpec{
						OldUpstream:    porchv1alpha2.PackageRevisionRef{Name: tt.oldUpstream.Name},
						NewUpstream:    porchv1alpha2.PackageRevisionRef{Name: tt.newUpstream.Name},
						CurrentPackage: porchv1alpha2.PackageRevisionRef{Name: current.Name},
						ForceUpgrade:   tt.force,
					}},
				},
			}

			_, err := r.upgradePackage(context.Background(), pr)
			assertUpgradeValidation(t, err, tt.wantErr)
		})
	}
}

func TestUpgradePackageValidatesSubpackageUpstreams(t *testing.T) {
	pkgV1 := upstreamPR("upstream", "pkg", 1)
	pkgV2 := upstreamPR("upstream", "pkg", 2)
	otherV1 := upstreamPR("upstream", "other", 1)
	otherV2 := upstreamPR("upstream", "other", 2)
	otherRepoV1 := upstreamPR("other", "pkg", 1)

	gitWithRepo := func(pr *porchv1alpha2.PackageRevision, repo string) *porchv1alpha2.GitLock {
		return lockWithRepo(pr, repo).Git
	}

	tests := []struct {
		name        string
		oldUpstream *porchv1alpha2.PackageRevision
		newUpstream *porchv1alpha2.PackageRevision
		force       bool
		kptfile     string
		wantErr     string
	}{
		{
			name:        "recorded upstream name is the old upstream",
			oldUpstream: pkgV1,
			newUpstream: pkgV2,
			kptfile:     subpackageKptfile(pkgV1.Name, lockOf(pkgV1).Git),
		},
		{
			name:        "recorded upstream name is used even if the git URL is stale after a rehome",
			oldUpstream: pkgV1,
			newUpstream: pkgV2,
			kptfile:     subpackageKptfile(pkgV1.Name, gitWithRepo(pkgV1, "https://example.com/previous-home.git")),
		},
		{
			name:        "recorded upstream name is another revision",
			oldUpstream: pkgV1,
			newUpstream: pkgV2,
			kptfile:     subpackageKptfile(pkgV2.Name, lockOf(pkgV2).Git),
			wantErr:     "does not match the actual (local) upstream package revision",
		},
		{
			name:        "old and new upstreams from a package that was not cloned from",
			oldUpstream: otherV1,
			newUpstream: otherV2,
			kptfile:     subpackageKptfile(pkgV1.Name, lockOf(pkgV1).Git),
			wantErr:     "does not match the actual (local) upstream package revision",
		},
		{
			name:        "new upstream from another package",
			oldUpstream: pkgV1,
			newUpstream: otherV2,
			kptfile:     subpackageKptfile(pkgV1.Name, lockOf(pkgV1).Git),
			wantErr:     "not a revision of the same package",
		},
		{
			name:        "no recorded name, git location of the old upstream",
			oldUpstream: pkgV1,
			newUpstream: pkgV2,
			kptfile:     subpackageKptfile("", lockOf(pkgV1).Git),
		},
		{
			name:        "no recorded name, git location at the old upstream's directory in the cloned repository",
			oldUpstream: pkgV1,
			newUpstream: pkgV2,
			kptfile:     subpackageKptfile("", rawLockOf(pkgV1).Git),
		},
		{
			name:        "no recorded name, git location of another package in the cloned repository",
			oldUpstream: pkgV1,
			newUpstream: pkgV2,
			kptfile:     subpackageKptfile("", rawLockOf(otherV1).Git),
			wantErr:     `does not match the actual (local) upstream package "catalog/other"`,
		},
		{
			name:        "no recorded name, git URL without .git suffix",
			oldUpstream: pkgV1,
			newUpstream: pkgV2,
			kptfile:     subpackageKptfile("", gitWithRepo(pkgV1, strings.TrimSuffix(upstreamGitURL, ".git"))),
		},
		{
			name:        "no recorded name, git location in another repository",
			oldUpstream: pkgV1,
			newUpstream: pkgV2,
			kptfile:     subpackageKptfile("", lockOf(otherRepoV1).Git),
			wantErr:     `does not match the actual (local) upstream repository "https://example.com/other"`,
		},
		{
			name:        "no recorded name, git location of another package",
			oldUpstream: pkgV1,
			newUpstream: pkgV2,
			kptfile:     subpackageKptfile("", lockOf(otherV1).Git),
			wantErr:     `does not match the actual (local) upstream package "catalog/other"`,
		},
		{
			name:        "no recorded name, git location at another revision",
			oldUpstream: pkgV1,
			newUpstream: pkgV2,
			kptfile:     subpackageKptfile("", lockOf(pkgV2).Git),
			wantErr:     "does not match the actual (local) upstream revision (v2)",
		},
		{
			name:        "no recorded name, git ref not managed by Porch",
			oldUpstream: pkgV1,
			newUpstream: pkgV2,
			kptfile:     subpackageKptfile("", &porchv1alpha2.GitLock{Repo: upstreamGitURL, Directory: "pkg", Ref: "main"}),
			wantErr:     "not managed by Porch",
		},
		{
			name:        "no upstream",
			oldUpstream: pkgV1,
			newUpstream: pkgV2,
			kptfile:     subpackageKptfile("", nil),
			wantErr:     "has no upstream source",
		},
		{
			name:        "subpackage Kptfile cannot be read",
			oldUpstream: pkgV1,
			newUpstream: pkgV2,
			kptfile:     "{{not valid yaml{{",
			wantErr:     "could not read the Kptfile of subpackage",
		},
		{
			name:        "force upgrade skips the validation",
			oldUpstream: otherV1,
			newUpstream: otherV2,
			force:       true,
			kptfile:     subpackageKptfile(pkgV1.Name, lockOf(pkgV1).Git),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pr := subpackageUpgradePR(tt.oldUpstream.Name, tt.newUpstream.Name, "downstream.pkg.ws", tt.force)

			mc := mockclient.NewMockClient(t)
			expectGetPR(mc, tt.oldUpstream)
			expectGetPR(mc, tt.newUpstream)
			expectGetPR(mc, pr)
			expectGetUpstreamRepository(mc, tt.oldUpstream, nil, nil)
			cache := mockrepository.NewMockPackageContentAccess(t)
			expectSubpackageContent(t, cache, pr, tt.kptfile)
			expectUpstreamContentUnreadable(cache)
			r := &PackageRevisionReconciler{Client: mc, ContentAccess: cache}

			_, err := r.upgradePackage(context.Background(), pr)
			assertUpgradeValidation(t, err, tt.wantErr)
		})
	}
}

// The current package of a subpackage upgrade must be pr itself. No lookups are
// expected.
func TestUpgradePackageRejectsSubpackageCurrentPackageMismatch(t *testing.T) {
	r := &PackageRevisionReconciler{
		Client:        mockclient.NewMockClient(t),
		ContentAccess: mockrepository.NewMockPackageContentAccess(t),
	}
	pr := subpackageUpgradePR("upstream.pkg.v1", "upstream.pkg.v2", "downstream.other.ws", false)

	_, err := r.upgradePackage(context.Background(), pr)
	assertUpgradeValidation(t, err, "is not the package revision being upgraded")
}

// ForceUpgrade does not skip the subpackage current package check.
func TestUpgradePackageForceNotSkipsSubpackageCurrentPackageCheck(t *testing.T) {
	pkgV1 := upstreamPR("upstream", "pkg", 1)
	pkgV2 := upstreamPR("upstream", "pkg", 2)
	pr := subpackageUpgradePR(pkgV1.Name, pkgV2.Name, "downstream.other.ws", true)

	mc := mockclient.NewMockClient(t)
	cache := mockrepository.NewMockPackageContentAccess(t)
	r := &PackageRevisionReconciler{Client: mc, ContentAccess: cache}

	_, err := r.upgradePackage(context.Background(), pr)
	assertUpgradeValidation(t, err, "is not the package revision being upgraded")
}

const (
	upstreamGitURL = "https://example.com/blueprints.git"
	otherGitURL    = "https://example.com/other.git"
	// upstreamGitDir is the directory of the upstream repositories within their git repos.
	upstreamGitDir = "catalog"
)

// upstreamPR returns a published upstream package revision whose selfLock is
// laid out as in git: directory is the package path, ref is
// "<repository directory>/<package path>/v<revision>".
func upstreamPR(repo, pkg string, revision int) *porchv1alpha2.PackageRevision {
	gitURL := upstreamGitURL
	if repo != "upstream" {
		gitURL = otherGitURL
	}
	ws := fmt.Sprintf("v%d", revision)
	return &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      repo + "." + strings.ReplaceAll(pkg, "/", ".") + "." + ws,
		},
		Spec: porchv1alpha2.PackageRevisionSpec{
			RepositoryName: repo,
			PackageName:    pkg,
			WorkspaceName:  ws,
			Lifecycle:      porchv1alpha2.PackageRevisionLifecyclePublished,
		},
		Status: porchv1alpha2.PackageRevisionStatus{
			Revision: revision,
			SelfLock: &porchv1alpha2.Locator{
				Type: "git",
				Git: &porchv1alpha2.GitLock{
					Repo:      gitURL,
					Directory: pkg,
					Ref:       path.Join(upstreamGitDir, pkg, ws),
					Commit:    "0123456789abcdef",
				},
			},
		},
	}
}

// lockOf returns the lock a package cloned from pr records as its upstream lock.
func lockOf(pr *porchv1alpha2.PackageRevision) *porchv1alpha2.Locator {
	return pr.Status.SelfLock.DeepCopy()
}

// lockWithRepo returns the lock of pr with its git repository URL replaced.
func lockWithRepo(pr *porchv1alpha2.PackageRevision, repo string) *porchv1alpha2.Locator {
	lock := lockOf(pr)
	lock.Git.Repo = repo
	return lock
}

// rawLockOf returns the lock of a raw git clone of pr's package.
func rawLockOf(pr *porchv1alpha2.PackageRevision) *porchv1alpha2.Locator {
	lock := lockOf(pr)
	lock.Git.Directory = path.Join(upstreamGitDir, pr.Spec.PackageName)
	return lock
}

// gitCloneSource is the source of a clone from a git URL.
func gitCloneSource() *porchv1alpha2.PackageSource {
	return &porchv1alpha2.PackageSource{CloneFrom: &porchv1alpha2.UpstreamPackage{
		Git: &porchv1alpha2.GitPackage{Repo: upstreamGitURL},
	}}
}

// expectGetUpstreamRepository makes the Repository of upstream readable. A nil
// spec is a git repository with directory upstreamGitDir.
func expectGetUpstreamRepository(mc *mockclient.MockClient, upstream *porchv1alpha2.PackageRevision, spec *configapi.RepositorySpec, err error) {
	if spec == nil {
		spec = &configapi.RepositorySpec{Type: configapi.RepositoryTypeGit, Git: &configapi.GitRepository{Repo: upstreamGitURL, Directory: upstreamGitDir}}
	}
	mc.EXPECT().Get(mock.Anything, client.ObjectKey{Namespace: upstream.Namespace, Name: upstream.Spec.RepositoryName}, mock.AnythingOfType("*v1alpha1.Repository")).
		RunAndReturn(func(_ context.Context, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
			if err != nil {
				return err
			}
			obj.(*configapi.Repository).Spec = *spec
			return nil
		}).Maybe()
}

func cloneSource(upstream *porchv1alpha2.PackageRevision) *porchv1alpha2.PackageSource {
	return &porchv1alpha2.PackageSource{CloneFrom: &porchv1alpha2.UpstreamPackage{
		UpstreamRef: &porchv1alpha2.PackageRevisionRef{Name: upstream.Name},
	}}
}

func copySource(name string) *porchv1alpha2.PackageSource {
	return &porchv1alpha2.PackageSource{CopyFrom: &porchv1alpha2.PackageRevisionRef{Name: name}}
}

// downstreamPR returns a published downstream package revision of package "pkg".
func downstreamPR(ws string, source *porchv1alpha2.PackageSource, upstreamLock *porchv1alpha2.Locator) *porchv1alpha2.PackageRevision {
	return &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "downstream.pkg." + ws},
		Spec: porchv1alpha2.PackageRevisionSpec{
			RepositoryName: "downstream",
			PackageName:    "pkg",
			WorkspaceName:  ws,
			Lifecycle:      porchv1alpha2.PackageRevisionLifecyclePublished,
			Source:         source,
		},
		Status: porchv1alpha2.PackageRevisionStatus{UpstreamLock: upstreamLock},
	}
}

// expectGetPR makes looking up pr by name return it.
func expectGetPR(mc *mockclient.MockClient, pr *porchv1alpha2.PackageRevision) {
	mc.EXPECT().Get(mock.Anything, client.ObjectKey{Namespace: pr.Namespace, Name: pr.Name}, mock.AnythingOfType("*v1alpha2.PackageRevision")).
		RunAndReturn(func(_ context.Context, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
			pr.DeepCopyInto(obj.(*porchv1alpha2.PackageRevision))
			return nil
		})
}

// expectGetPRNotFound makes looking up the named package revision fail with not found.
func expectGetPRNotFound(mc *mockclient.MockClient, name string) {
	mc.EXPECT().Get(mock.Anything, client.ObjectKey{Namespace: "default", Name: name}, mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Return(apierrors.NewNotFound(schema.GroupResource{Group: porchv1alpha2.SchemeGroupVersion.Group, Resource: "packagerevisions"}, name))
}

// expectGetPRError makes looking up the named package revision fail with an error other than not found.
func expectGetPRError(mc *mockclient.MockClient, name string) {
	mc.EXPECT().Get(mock.Anything, client.ObjectKey{Namespace: "default", Name: name}, mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Return(assert.AnError)
}

// expectUpstreamContentUnreadable makes content reads fail, so an upgrade that
// passes validation stops at its first upstream read.
func expectUpstreamContentUnreadable(cache *mockrepository.MockPackageContentAccess) {
	cache.EXPECT().GetPackageContent(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil, assert.AnError).Maybe()
}

// assertUpgradeValidation checks that err is a validation error containing
// wantErr or, if wantErr is empty, that validation passed and the upgrade failed
// at the first upstream read.
func assertUpgradeValidation(t *testing.T, err error, wantErr string) {
	t.Helper()
	require.Error(t, err)
	if wantErr == "" {
		assert.NotContains(t, err.Error(), "invalid upstream package reference")
		assert.ErrorContains(t, err, "failed to read old upstream resources")
		return
	}
	assert.ErrorContains(t, err, "invalid upstream package reference")
	assert.ErrorContains(t, err, wantErr)
}

// subpackageKptfile returns the Kptfile of subpackage "sub" with the given
// upstream name and git location; both empty means no upstream.
func subpackageKptfile(refName string, git *porchv1alpha2.GitLock) string {
	kptfile := "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: sub\n"
	if refName == "" && git == nil {
		return kptfile
	}
	kptfile += "upstream:\n  type: git\n"
	if git != nil {
		kptfile += fmt.Sprintf("  git:\n    repo: %s\n    directory: %s\n    ref: %s\n", git.Repo, git.Directory, git.Ref)
	}
	if refName != "" {
		kptfile += fmt.Sprintf("  ref:\n    name: %s\n", refName)
	}
	return kptfile
}

// subpackageUpgradePR returns draft "downstream.pkg.ws" requesting an upgrade of
// its subpackage "sub".
func subpackageUpgradePR(oldUpstream, newUpstream, currentPackage string, force bool) *porchv1alpha2.PackageRevision {
	return &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "downstream.pkg.ws"},
		Spec: porchv1alpha2.PackageRevisionSpec{
			RepositoryName: "downstream",
			PackageName:    "pkg",
			WorkspaceName:  "ws",
			Lifecycle:      porchv1alpha2.PackageRevisionLifecycleDraft,
			SubpackageOperation: &porchv1alpha2.SubpackageOperation{
				SubpackageDir: "sub",
				Upgrade: &porchv1alpha2.PackageUpgradeSpec{
					OldUpstream:    porchv1alpha2.PackageRevisionRef{Name: oldUpstream},
					NewUpstream:    porchv1alpha2.PackageRevisionRef{Name: newUpstream},
					CurrentPackage: porchv1alpha2.PackageRevisionRef{Name: currentPackage},
					ForceUpgrade:   force,
				},
			},
		},
	}
}

// expectPackageContent makes reading pr return resources.
func expectPackageContent(t *testing.T, cache *mockrepository.MockPackageContentAccess, pr *porchv1alpha2.PackageRevision, resources map[string]string) {
	content := mockrepository.NewMockPackageContent(t)
	content.EXPECT().GetResourceContents(mock.Anything).Return(resources, nil)
	cache.EXPECT().GetPackageContent(mock.Anything,
		key.RepositoryKey{Namespace: pr.Namespace, Name: pr.Spec.RepositoryName},
		pr.Spec.PackageName, pr.Spec.WorkspaceName).Return(content, nil)
}

// expectSubpackageContent makes reading current return a package with subpackage
// "sub" whose Kptfile is kptfile.
func expectSubpackageContent(t *testing.T, cache *mockrepository.MockPackageContentAccess, current *porchv1alpha2.PackageRevision, kptfile string) {
	expectPackageContent(t, cache, current, map[string]string{
		"Kptfile":                          "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: pkg\n",
		path.Join("sub", "Kptfile"):        kptfile,
		path.Join("sub", "configmap.yaml"): "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cm\n",
	})
}
