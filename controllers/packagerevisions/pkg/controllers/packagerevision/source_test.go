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

	"github.com/kptdev/porch/api/porch/key"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	kptfilev1 "github.com/kptdev/kpt/api/kptfile/v1"
	porchv1alpha2 "github.com/kptdev/porch/api/porch/v1alpha2"
	configapi "github.com/kptdev/porch/api/porchconfig/v1alpha1"
	mockclient "github.com/kptdev/porch/test/mockery/mocks/external/sigs.k8s.io/controller-runtime/pkg/client"
	mockrepository "github.com/kptdev/porch/test/mockery/mocks/porch/pkg/repository"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestApplySourceInit(t *testing.T) {
	r := &PackageRevisionReconciler{}
	pr := &porchv1alpha2.PackageRevision{
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName: "test-pkg",
			Source: &porchv1alpha2.PackageSource{
				Init: &porchv1alpha2.PackageInitSpec{
					Description: "a test package",
				},
			},
		},
	}

	source, initFunction := r.selectPackageSourceAction(pr)
	assert.Equal(t, "init", source)
	expectedFunction := prResourceOperation(initPackage)
	assert.Equal(t, fmt.Sprintf("%#v", expectedFunction), fmt.Sprintf("%#v", initFunction))

	resources, err := r.runSourceAction(context.Background(), pr)
	require.NoError(t, err)
	assert.Contains(t, resources, "Kptfile")
	assert.Contains(t, resources["Kptfile"], "test-pkg")
	assert.Contains(t, resources["Kptfile"], "a test package")
}

func TestApplySourceSkipsWhenAlreadyCreated(t *testing.T) {
	r := &PackageRevisionReconciler{}
	pr := &porchv1alpha2.PackageRevision{
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName: "test-pkg",
			Source: &porchv1alpha2.PackageSource{
				Init: &porchv1alpha2.PackageInitSpec{},
			},
		},
		Status: porchv1alpha2.PackageRevisionStatus{
			CreationSource: "init",
		},
	}

	source, initFunction := r.selectPackageSourceAction(pr)
	assert.Equal(t, "no-op", source)
	expectedFunction := prResourceOperation(noOp)
	assert.Equal(t, fmt.Sprintf("%#v", expectedFunction), fmt.Sprintf("%#v", initFunction))

	resources, err := r.runSourceAction(context.Background(), pr)
	assert.NoError(t, err)
	assert.Nil(t, resources)
}

func TestApplySourceSkipsWhenNoSource(t *testing.T) {
	r := &PackageRevisionReconciler{}
	pr := &porchv1alpha2.PackageRevision{
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName: "test-pkg",
		},
	}

	source, createFunction := r.selectPackageSourceAction(pr)
	assert.Equal(t, "no-op", source)
	expectedFunction := prResourceOperation(noOp)
	assert.Equal(t, fmt.Sprintf("%#v", expectedFunction), fmt.Sprintf("%#v", createFunction))

	resources, err := r.runSourceAction(context.Background(), pr)
	assert.NoError(t, err)
	assert.Nil(t, resources)
}

func TestInitPackage(t *testing.T) {
	pr := &porchv1alpha2.PackageRevision{
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName: "my-pkg",
			Source: &porchv1alpha2.PackageSource{
				Init: &porchv1alpha2.PackageInitSpec{
					Description: "my description",
					Keywords:    []string{"kw1", "kw2"},
					Site:        "https://example.com",
				},
			},
		},
	}
	resources, err := initPackage(context.Background(), pr)
	require.NoError(t, err)

	kptfile, ok := resources["Kptfile"]
	require.True(t, ok, "Kptfile should exist")
	assert.Contains(t, kptfile, "my-pkg")
	assert.Contains(t, kptfile, "my description")
}

func TestInitPackageEmpty(t *testing.T) {
	pr := &porchv1alpha2.PackageRevision{
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName: "empty-pkg",
			Source: &porchv1alpha2.PackageSource{
				Init: &porchv1alpha2.PackageInitSpec{},
			},
		},
	}
	resources, err := initPackage(context.Background(), pr)
	require.NoError(t, err)

	_, ok := resources["Kptfile"]
	assert.True(t, ok, "Kptfile should exist even with empty spec")
}

func TestApplySourceEmptySourceStruct(t *testing.T) {
	r := &PackageRevisionReconciler{}
	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "test"},
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName: "test-pkg",
			Source:      &porchv1alpha2.PackageSource{},
		},
	}

	_, err := r.runSourceAction(context.Background(), pr)
	assert.ErrorContains(t, err, "source has no fields set")
}

func TestApplySourceCopy(t *testing.T) {
	ctx := context.Background()

	mc := mockclient.NewMockClient(t)
	mc.EXPECT().Get(mock.Anything, client.ObjectKey{Namespace: "default", Name: "repo.pkg.v1"}, &porchv1alpha2.PackageRevision{}).
		RunAndReturn(func(_ context.Context, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
			src := obj.(*porchv1alpha2.PackageRevision)
			src.Spec.PackageName = "pkg"
			src.Spec.RepositoryName = "repo"
			src.Spec.WorkspaceName = "v1"
			src.Spec.Lifecycle = porchv1alpha2.PackageRevisionLifecyclePublished
			return nil
		})

	mockContent := mockrepository.NewMockPackageContent(t)
	mockContent.EXPECT().GetResourceContents(ctx).Return(map[string]string{"Kptfile": "test-content"}, nil)

	mockCache := mockrepository.NewMockPackageContentAccess(t)
	mockCache.EXPECT().GetPackageContent(ctx,
		key.RepositoryKey{Namespace: "default", Name: "repo"}, "pkg", "v1",
	).Return(mockContent, nil)

	r := &PackageRevisionReconciler{Client: mc, ContentAccess: mockCache}

	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "repo.pkg.v2", Namespace: "default"},
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "pkg",
			RepositoryName: "repo",
			WorkspaceName:  "v2",
			Source: &porchv1alpha2.PackageSource{
				CopyFrom: &porchv1alpha2.PackageRevisionRef{Name: "repo.pkg.v1"},
			},
		},
	}

	source, copyFunction := r.selectPackageSourceAction(pr)
	assert.Equal(t, "copy", source)
	expectedFunction := prResourceOperation(r.copyPackage)
	assert.Equal(t, fmt.Sprintf("%#v", expectedFunction), fmt.Sprintf("%#v", copyFunction))

	resources, err := r.runSourceAction(ctx, pr)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"Kptfile": "test-content"}, resources)
}

func TestApplySourceCopyDifferentRepo(t *testing.T) {
	mc := mockclient.NewMockClient(t)
	mc.EXPECT().Get(mock.Anything, client.ObjectKey{Namespace: "default", Name: "other-repo.pkg.v1"}, &porchv1alpha2.PackageRevision{}).
		RunAndReturn(func(_ context.Context, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
			src := obj.(*porchv1alpha2.PackageRevision)
			src.Spec.RepositoryName = "other-repo"
			src.Spec.Lifecycle = porchv1alpha2.PackageRevisionLifecyclePublished
			return nil
		})

	r := &PackageRevisionReconciler{Client: mc}

	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "repo.pkg.v2", Namespace: "default"},
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "pkg",
			RepositoryName: "repo",
			WorkspaceName:  "v2",
			Source: &porchv1alpha2.PackageSource{
				CopyFrom: &porchv1alpha2.PackageRevisionRef{Name: "other-repo.pkg.v1"},
			},
		},
	}

	_, err := r.runSourceAction(context.Background(), pr)
	assert.ErrorContains(t, err, "same repository")
}

func TestApplySourceCopyNotPublished(t *testing.T) {
	mc := mockclient.NewMockClient(t)
	mc.EXPECT().Get(mock.Anything, client.ObjectKey{Namespace: "default", Name: "repo.pkg.v1"}, &porchv1alpha2.PackageRevision{}).
		RunAndReturn(func(_ context.Context, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
			src := obj.(*porchv1alpha2.PackageRevision)
			src.Spec.PackageName = "pkg"
			src.Spec.RepositoryName = "repo"
			src.Spec.Lifecycle = porchv1alpha2.PackageRevisionLifecycleDraft
			return nil
		})

	r := &PackageRevisionReconciler{Client: mc}

	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "repo.pkg.v2", Namespace: "default"},
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "pkg",
			RepositoryName: "repo",
			WorkspaceName:  "v2",
			Source: &porchv1alpha2.PackageSource{
				CopyFrom: &porchv1alpha2.PackageRevisionRef{Name: "repo.pkg.v1"},
			},
		},
	}

	_, err := r.runSourceAction(context.Background(), pr)
	assert.ErrorContains(t, err, "must be published")
}

func TestApplySourceCopyNotFound(t *testing.T) {
	mc := mockclient.NewMockClient(t)
	mc.EXPECT().Get(mock.Anything, client.ObjectKey{Namespace: "default", Name: "repo.pkg.v1"}, &porchv1alpha2.PackageRevision{}).
		Return(assert.AnError)

	r := &PackageRevisionReconciler{Client: mc}

	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "repo.pkg.v2", Namespace: "default"},
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "pkg",
			RepositoryName: "repo",
			WorkspaceName:  "v2",
			Source: &porchv1alpha2.PackageSource{
				CopyFrom: &porchv1alpha2.PackageRevisionRef{Name: "repo.pkg.v1"},
			},
		},
	}

	_, err := r.runSourceAction(context.Background(), pr)
	assert.ErrorContains(t, err, "failed to get source package")
}

func TestApplySourceCopyDifferentPackageName(t *testing.T) {
	mc := mockclient.NewMockClient(t)
	mc.EXPECT().Get(mock.Anything, client.ObjectKey{Namespace: "default", Name: "repo.other-pkg.v1"}, &porchv1alpha2.PackageRevision{}).
		RunAndReturn(func(_ context.Context, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
			src := obj.(*porchv1alpha2.PackageRevision)
			src.Spec.PackageName = "other-pkg"
			src.Spec.RepositoryName = "repo"
			src.Spec.Lifecycle = porchv1alpha2.PackageRevisionLifecyclePublished
			return nil
		})

	r := &PackageRevisionReconciler{Client: mc}

	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "repo.pkg.v2", Namespace: "default"},
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "pkg",
			RepositoryName: "repo",
			WorkspaceName:  "v2",
			Source: &porchv1alpha2.PackageSource{
				CopyFrom: &porchv1alpha2.PackageRevisionRef{Name: "repo.other-pkg.v1"},
			},
		},
	}

	_, err := r.runSourceAction(context.Background(), pr)
	assert.ErrorContains(t, err, "same package")
}

func TestApplySourceCloneUpstreamRef(t *testing.T) {
	ctx := context.Background()

	mc := mockclient.NewMockClient(t)
	mc.EXPECT().Get(mock.Anything, client.ObjectKey{Namespace: "default", Name: "upstream-repo.upstream-pkg.v1"}, &porchv1alpha2.PackageRevision{}).
		RunAndReturn(func(_ context.Context, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
			src := obj.(*porchv1alpha2.PackageRevision)
			src.Spec.PackageName = "upstream-pkg"
			src.Spec.RepositoryName = "upstream-repo"
			src.Spec.WorkspaceName = "v1"
			src.Spec.Lifecycle = porchv1alpha2.PackageRevisionLifecyclePublished
			return nil
		})

	mockContent := mockrepository.NewMockPackageContent(t)
	mockContent.EXPECT().GetResourceContents(ctx).Return(map[string]string{
		"Kptfile": "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: upstream-pkg\n",
	}, nil)
	mockContent.EXPECT().GetLock(ctx).Return(
		kptfilev1.Upstream{Type: kptfilev1.GitOrigin, Git: &kptfilev1.Git{Repo: "https://example.com/repo.git", Directory: "/upstream-pkg", Ref: "v1"}},
		kptfilev1.Locator{Type: kptfilev1.GitOrigin, Git: &kptfilev1.GitLock{Repo: "https://example.com/repo.git", Directory: "/upstream-pkg", Ref: "v1", Commit: "abc123"}},
		nil,
	)

	mockCache := mockrepository.NewMockPackageContentAccess(t)
	mockCache.EXPECT().GetPackageContent(ctx,
		key.RepositoryKey{Namespace: "default", Name: "upstream-repo"}, "upstream-pkg", "v1",
	).Return(mockContent, nil)

	r := &PackageRevisionReconciler{Client: mc, ContentAccess: mockCache}

	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "my-repo.my-pkg.v1", Namespace: "default"},
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "my-pkg",
			RepositoryName: "my-repo",
			WorkspaceName:  "v1",
			Source: &porchv1alpha2.PackageSource{
				CloneFrom: &porchv1alpha2.UpstreamPackage{
					UpstreamRef: &porchv1alpha2.PackageRevisionRef{Name: "upstream-repo.upstream-pkg.v1"},
				},
			},
		},
	}

	source, cloneFunction := r.selectPackageSourceAction(pr)
	assert.Equal(t, "clone", source)
	expectedFunction := prResourceOperation(r.clonePackage)
	assert.Equal(t, fmt.Sprintf("%#v", expectedFunction), fmt.Sprintf("%#v", cloneFunction))

	resources, err := r.runSourceAction(ctx, pr)
	require.NoError(t, err)
	assert.Contains(t, resources, "Kptfile")
	// Kptfile should have been updated with upstream info and renamed to my-pkg
	assert.Contains(t, resources["Kptfile"], "my-pkg")
}

func TestApplySourceCloneUpstreamRefNotPublished(t *testing.T) {
	mc := mockclient.NewMockClient(t)
	mc.EXPECT().Get(mock.Anything, client.ObjectKey{Namespace: "default", Name: "upstream-repo.pkg.v1"}, &porchv1alpha2.PackageRevision{}).
		RunAndReturn(func(_ context.Context, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
			src := obj.(*porchv1alpha2.PackageRevision)
			src.Spec.PackageName = "pkg"
			src.Spec.RepositoryName = "upstream-repo"
			src.Spec.Lifecycle = porchv1alpha2.PackageRevisionLifecycleDraft
			return nil
		})

	r := &PackageRevisionReconciler{Client: mc}

	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "my-repo.pkg.v1", Namespace: "default"},
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "pkg",
			RepositoryName: "my-repo",
			WorkspaceName:  "v1",
			Source: &porchv1alpha2.PackageSource{
				CloneFrom: &porchv1alpha2.UpstreamPackage{
					UpstreamRef: &porchv1alpha2.PackageRevisionRef{Name: "upstream-repo.pkg.v1"},
				},
			},
		},
	}

	_, err := r.runSourceAction(context.Background(), pr)
	assert.ErrorContains(t, err, "must be published")
}

func TestApplySourceCloneUpstreamRefNotFound(t *testing.T) {
	mc := mockclient.NewMockClient(t)
	mc.EXPECT().Get(mock.Anything, client.ObjectKey{Namespace: "default", Name: "upstream-repo.pkg.v1"}, &porchv1alpha2.PackageRevision{}).
		Return(assert.AnError)

	r := &PackageRevisionReconciler{Client: mc}

	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "my-repo.pkg.v1", Namespace: "default"},
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "pkg",
			RepositoryName: "my-repo",
			WorkspaceName:  "v1",
			Source: &porchv1alpha2.PackageSource{
				CloneFrom: &porchv1alpha2.UpstreamPackage{
					UpstreamRef: &porchv1alpha2.PackageRevisionRef{Name: "upstream-repo.pkg.v1"},
				},
			},
		},
	}

	_, err := r.runSourceAction(context.Background(), pr)
	assert.ErrorContains(t, err, "failed to get upstream package")
}

func TestApplySourceCloneGit(t *testing.T) {
	ctx := context.Background()

	gitSpec := &porchv1alpha2.GitPackage{
		Repo:      "https://example.com/repo.git",
		Ref:       "v1",
		Directory: "/pkg",
	}

	mockFetcher := mockrepository.NewMockExternalPackageFetcher(t)
	mockFetcher.EXPECT().FetchExternalGitPackage(ctx, gitSpec, "default").Return(
		map[string]string{"Kptfile": "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: pkg\n"},
		kptfilev1.GitLock{Repo: "https://example.com/repo.git", Directory: "/pkg", Ref: "v1", Commit: "abc123"},
		nil,
	)

	r := &PackageRevisionReconciler{ExternalPackageFetcher: mockFetcher}

	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "my-repo.my-pkg.v1", Namespace: "default"},
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "my-pkg",
			RepositoryName: "my-repo",
			WorkspaceName:  "v1",
			Source: &porchv1alpha2.PackageSource{
				CloneFrom: &porchv1alpha2.UpstreamPackage{
					Git: gitSpec,
				},
			},
		},
	}

	source, cloneFunction := r.selectPackageSourceAction(pr)
	assert.Equal(t, "clone", source)
	expectedFunction := prResourceOperation(r.clonePackage)
	assert.Equal(t, fmt.Sprintf("%#v", expectedFunction), fmt.Sprintf("%#v", cloneFunction))

	resources, err := r.runSourceAction(ctx, pr)
	require.NoError(t, err)
	assert.Equal(t, "clone", source)
	assert.Contains(t, resources, "Kptfile")
	assert.Contains(t, resources["Kptfile"], "my-pkg")
}

func TestApplySourceCloneNoSourceSpecified(t *testing.T) {
	r := &PackageRevisionReconciler{}

	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "my-repo.pkg.v1", Namespace: "default"},
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "pkg",
			RepositoryName: "my-repo",
			WorkspaceName:  "v1",
			Source: &porchv1alpha2.PackageSource{
				CloneFrom: &porchv1alpha2.UpstreamPackage{},
			},
		},
	}

	_, err := r.runSourceAction(context.Background(), pr)
	assert.ErrorContains(t, err, "must specify either upstreamRef or git")
}

func TestApplySourceCloneUpstreamRefGetContentError(t *testing.T) {
	ctx := context.Background()

	mc := mockclient.NewMockClient(t)
	mc.EXPECT().Get(mock.Anything, client.ObjectKey{Namespace: "default", Name: "upstream-repo.pkg.v1"}, &porchv1alpha2.PackageRevision{}).
		RunAndReturn(func(_ context.Context, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
			src := obj.(*porchv1alpha2.PackageRevision)
			src.Spec.PackageName = "pkg"
			src.Spec.RepositoryName = "upstream-repo"
			src.Spec.WorkspaceName = "v1"
			src.Spec.Lifecycle = porchv1alpha2.PackageRevisionLifecyclePublished
			return nil
		})

	mockCache := mockrepository.NewMockPackageContentAccess(t)
	mockCache.EXPECT().GetPackageContent(ctx,
		key.RepositoryKey{Namespace: "default", Name: "upstream-repo"}, "pkg", "v1",
	).Return(nil, assert.AnError)

	r := &PackageRevisionReconciler{Client: mc, ContentAccess: mockCache}

	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "my-repo.pkg.v1", Namespace: "default"},
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "pkg",
			RepositoryName: "my-repo",
			WorkspaceName:  "v1",
			Source: &porchv1alpha2.PackageSource{
				CloneFrom: &porchv1alpha2.UpstreamPackage{
					UpstreamRef: &porchv1alpha2.PackageRevisionRef{Name: "upstream-repo.pkg.v1"},
				},
			},
		},
	}

	_, err := r.runSourceAction(ctx, pr)
	assert.ErrorContains(t, err, "failed to get upstream package content")
}

func TestApplySourceCloneUpstreamRefGetLockError(t *testing.T) {
	ctx := context.Background()

	mc := mockclient.NewMockClient(t)
	mc.EXPECT().Get(mock.Anything, client.ObjectKey{Namespace: "default", Name: "upstream-repo.pkg.v1"}, &porchv1alpha2.PackageRevision{}).
		RunAndReturn(func(_ context.Context, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
			src := obj.(*porchv1alpha2.PackageRevision)
			src.Spec.PackageName = "pkg"
			src.Spec.RepositoryName = "upstream-repo"
			src.Spec.WorkspaceName = "v1"
			src.Spec.Lifecycle = porchv1alpha2.PackageRevisionLifecyclePublished
			return nil
		})

	mockContent := mockrepository.NewMockPackageContent(t)
	mockContent.EXPECT().GetResourceContents(ctx).Return(map[string]string{"Kptfile": "test"}, nil)
	mockContent.EXPECT().GetLock(ctx).Return(kptfilev1.Upstream{}, kptfilev1.Locator{}, assert.AnError)

	mockCache := mockrepository.NewMockPackageContentAccess(t)
	mockCache.EXPECT().GetPackageContent(ctx,
		key.RepositoryKey{Namespace: "default", Name: "upstream-repo"}, "pkg", "v1",
	).Return(mockContent, nil)

	r := &PackageRevisionReconciler{Client: mc, ContentAccess: mockCache}

	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "my-repo.pkg.v1", Namespace: "default"},
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "pkg",
			RepositoryName: "my-repo",
			WorkspaceName:  "v1",
			Source: &porchv1alpha2.PackageSource{
				CloneFrom: &porchv1alpha2.UpstreamPackage{
					UpstreamRef: &porchv1alpha2.PackageRevisionRef{Name: "upstream-repo.pkg.v1"},
				},
			},
		},
	}

	_, err := r.runSourceAction(ctx, pr)
	assert.ErrorContains(t, err, "failed to get upstream lock")
}

func TestApplySourceCloneGitFetchError(t *testing.T) {
	ctx := context.Background()

	gitSpec := &porchv1alpha2.GitPackage{
		Repo:      "https://example.com/repo.git",
		Ref:       "v1",
		Directory: "/pkg",
	}

	mockFetcher := mockrepository.NewMockExternalPackageFetcher(t)
	mockFetcher.EXPECT().FetchExternalGitPackage(ctx, gitSpec, "default").
		Return(nil, kptfilev1.GitLock{}, assert.AnError)

	r := &PackageRevisionReconciler{ExternalPackageFetcher: mockFetcher}

	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "my-repo.pkg.v1", Namespace: "default"},
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "pkg",
			RepositoryName: "my-repo",
			WorkspaceName:  "v1",
			Source: &porchv1alpha2.PackageSource{
				CloneFrom: &porchv1alpha2.UpstreamPackage{
					Git: gitSpec,
				},
			},
		},
	}

	_, err := r.runSourceAction(ctx, pr)
	assert.ErrorContains(t, err, "failed to fetch from git")
}

func TestApplySourceCloneUpstreamRefGetResourcesError(t *testing.T) {
	ctx := context.Background()

	mc := mockclient.NewMockClient(t)
	mc.EXPECT().Get(mock.Anything, client.ObjectKey{Namespace: "default", Name: "upstream-repo.pkg.v1"}, &porchv1alpha2.PackageRevision{}).
		RunAndReturn(func(_ context.Context, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
			src := obj.(*porchv1alpha2.PackageRevision)
			src.Spec.PackageName = "pkg"
			src.Spec.RepositoryName = "upstream-repo"
			src.Spec.WorkspaceName = "v1"
			src.Spec.Lifecycle = porchv1alpha2.PackageRevisionLifecyclePublished
			return nil
		})

	mockContent := mockrepository.NewMockPackageContent(t)
	mockContent.EXPECT().GetResourceContents(ctx).Return(nil, assert.AnError)

	mockCache := mockrepository.NewMockPackageContentAccess(t)
	mockCache.EXPECT().GetPackageContent(ctx,
		key.RepositoryKey{Namespace: "default", Name: "upstream-repo"}, "pkg", "v1",
	).Return(mockContent, nil)

	r := &PackageRevisionReconciler{Client: mc, ContentAccess: mockCache}

	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "my-repo.pkg.v1", Namespace: "default"},
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "pkg",
			RepositoryName: "my-repo",
			WorkspaceName:  "v1",
			Source: &porchv1alpha2.PackageSource{
				CloneFrom: &porchv1alpha2.UpstreamPackage{
					UpstreamRef: &porchv1alpha2.PackageRevisionRef{Name: "upstream-repo.pkg.v1"},
				},
			},
		},
	}

	_, err := r.runSourceAction(ctx, pr)
	assert.ErrorContains(t, err, "failed to read upstream resources")
}

func TestApplySourceCloneIdempotent(t *testing.T) {
	r := &PackageRevisionReconciler{}
	pr := &porchv1alpha2.PackageRevision{
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName: "pkg",
			Source: &porchv1alpha2.PackageSource{
				CloneFrom: &porchv1alpha2.UpstreamPackage{
					UpstreamRef: &porchv1alpha2.PackageRevisionRef{Name: "upstream-repo.pkg.v1"},
				},
			},
		},
		Status: porchv1alpha2.PackageRevisionStatus{
			CreationSource: "clone",
		},
	}

	source, cloneFunction := r.selectPackageSourceAction(pr)
	assert.Equal(t, "no-op", source)
	expectedFunction := prResourceOperation(noOp)
	assert.Equal(t, fmt.Sprintf("%#v", expectedFunction), fmt.Sprintf("%#v", cloneFunction))

	resources, err := r.runSourceAction(context.Background(), pr)
	assert.NoError(t, err)
	assert.Nil(t, resources)
}

func TestApplySourceUpgrade(t *testing.T) {
	ctx := context.Background()

	mc := mockclient.NewMockClient(t)
	// oldUpstream
	mc.EXPECT().Get(mock.Anything, client.ObjectKey{Namespace: "default", Name: "upstream.pkg.v1"}, &porchv1alpha2.PackageRevision{}).
		RunAndReturn(func(_ context.Context, k client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
			pr := obj.(*porchv1alpha2.PackageRevision)
			pr.Name = k.Name
			pr.Namespace = "default"
			pr.Spec.PackageName = "pkg"
			pr.Spec.RepositoryName = "upstream"
			pr.Spec.WorkspaceName = "v1"
			pr.Spec.Lifecycle = porchv1alpha2.PackageRevisionLifecyclePublished
			return nil
		})
	// newUpstream
	mc.EXPECT().Get(mock.Anything, client.ObjectKey{Namespace: "default", Name: "upstream.pkg.v2"}, &porchv1alpha2.PackageRevision{}).
		RunAndReturn(func(_ context.Context, k client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
			pr := obj.(*porchv1alpha2.PackageRevision)
			pr.Name = k.Name
			pr.Namespace = "default"
			pr.Spec.PackageName = "pkg"
			pr.Spec.RepositoryName = "upstream"
			pr.Spec.WorkspaceName = "v2"
			pr.Spec.Lifecycle = porchv1alpha2.PackageRevisionLifecyclePublished
			return nil
		})
	// currentPackage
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

	kptfileContent := "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: pkg\n"

	// oldUpstream content
	oldContent := mockrepository.NewMockPackageContent(t)
	oldContent.EXPECT().GetResourceContents(ctx).Return(map[string]string{"Kptfile": kptfileContent}, nil)

	// newUpstream content — used for both resources and lock
	newContent := mockrepository.NewMockPackageContent(t)
	newContent.EXPECT().GetResourceContents(ctx).Return(map[string]string{
		"Kptfile":  kptfileContent,
		"new.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: new\n",
	}, nil)
	newContent.EXPECT().GetLock(ctx).Return(
		kptfilev1.Upstream{Type: kptfilev1.GitOrigin, Git: &kptfilev1.Git{Repo: "https://example.com/upstream.git", Directory: "/pkg", Ref: "v2"}},
		kptfilev1.Locator{Type: kptfilev1.GitOrigin, Git: &kptfilev1.GitLock{Repo: "https://example.com/upstream.git", Directory: "/pkg", Ref: "v2", Commit: "def456"}},
		nil,
	)

	// currentPackage content
	currentContent := mockrepository.NewMockPackageContent(t)
	currentContent.EXPECT().GetResourceContents(ctx).Return(map[string]string{
		"Kptfile":    kptfileContent,
		"local.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: local\n",
	}, nil)

	mockCache := mockrepository.NewMockPackageContentAccess(t)
	mockCache.EXPECT().GetPackageContent(ctx,
		key.RepositoryKey{Namespace: "default", Name: "upstream"}, "pkg", "v1",
	).Return(oldContent, nil)
	mockCache.EXPECT().GetPackageContent(ctx,
		key.RepositoryKey{Namespace: "default", Name: "upstream"}, "pkg", "v2",
	).Return(newContent, nil)
	mockCache.EXPECT().GetPackageContent(ctx,
		key.RepositoryKey{Namespace: "default", Name: "downstream"}, "pkg", "v1",
	).Return(currentContent, nil)

	r := &PackageRevisionReconciler{Client: mc, ContentAccess: mockCache}

	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "downstream.pkg.v2", Namespace: "default"},
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "pkg",
			RepositoryName: "downstream",
			WorkspaceName:  "v2",
			Source: &porchv1alpha2.PackageSource{
				Upgrade: &porchv1alpha2.PackageUpgradeSpec{
					OldUpstream:    porchv1alpha2.PackageRevisionRef{Name: "upstream.pkg.v1"},
					NewUpstream:    porchv1alpha2.PackageRevisionRef{Name: "upstream.pkg.v2"},
					CurrentPackage: porchv1alpha2.PackageRevisionRef{Name: "downstream.pkg.v1"},
				},
			},
		},
	}

	source, upgradeFunction := r.selectPackageSourceAction(pr)
	assert.Equal(t, "upgrade", source)
	expectedFunction := prResourceOperation(r.upgradePackage)
	assert.Equal(t, fmt.Sprintf("%#v", expectedFunction), fmt.Sprintf("%#v", upgradeFunction))

	resources, err := r.runSourceAction(ctx, pr)
	require.NoError(t, err)
	// Should contain both local and new upstream resources after merge.
	assert.Contains(t, resources, "local.yaml")
	assert.Contains(t, resources, "new.yaml")
	assert.Contains(t, resources, "Kptfile")
	// Kptfile should reference new upstream.
	assert.Contains(t, resources["Kptfile"], "v2")
}

func TestApplySourceUpgradeOldUpstreamNotFound(t *testing.T) {
	mc := mockclient.NewMockClient(t)
	cache := mockrepository.NewMockPackageContentAccess(t)
	expectReadableCurrentPackage(t, mc, cache)
	mc.EXPECT().Get(mock.Anything, client.ObjectKey{Namespace: "default", Name: "upstream.pkg.v1"}, &porchv1alpha2.PackageRevision{}).
		Return(assert.AnError)

	r := &PackageRevisionReconciler{Client: mc, ContentAccess: cache}

	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "downstream.pkg.v2", Namespace: "default"},
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "pkg",
			RepositoryName: "downstream",
			Source: &porchv1alpha2.PackageSource{
				Upgrade: &porchv1alpha2.PackageUpgradeSpec{
					OldUpstream:    porchv1alpha2.PackageRevisionRef{Name: "upstream.pkg.v1"},
					NewUpstream:    porchv1alpha2.PackageRevisionRef{Name: "upstream.pkg.v2"},
					CurrentPackage: porchv1alpha2.PackageRevisionRef{Name: "downstream.pkg.v1"},
				},
			},
		},
	}

	_, err := r.runSourceAction(context.Background(), pr)
	assert.ErrorContains(t, err, "old upstream")
	assert.ErrorContains(t, err, "failed to get package")
}

func TestApplySourceUpgradeNewUpstreamNotPublished(t *testing.T) {
	mc := mockclient.NewMockClient(t)
	cache := mockrepository.NewMockPackageContentAccess(t)
	expectReadableCurrentPackage(t, mc, cache)
	mc.EXPECT().Get(mock.Anything, client.ObjectKey{Namespace: "default", Name: "upstream.pkg.v1"}, &porchv1alpha2.PackageRevision{}).
		RunAndReturn(func(_ context.Context, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
			obj.(*porchv1alpha2.PackageRevision).Spec.Lifecycle = porchv1alpha2.PackageRevisionLifecyclePublished
			return nil
		})
	mc.EXPECT().Get(mock.Anything, client.ObjectKey{Namespace: "default", Name: "upstream.pkg.v2"}, &porchv1alpha2.PackageRevision{}).
		RunAndReturn(func(_ context.Context, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
			obj.(*porchv1alpha2.PackageRevision).Spec.Lifecycle = porchv1alpha2.PackageRevisionLifecycleDraft
			return nil
		})

	r := &PackageRevisionReconciler{Client: mc, ContentAccess: cache}

	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "downstream.pkg.v2", Namespace: "default"},
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "pkg",
			RepositoryName: "downstream",
			Source: &porchv1alpha2.PackageSource{
				Upgrade: &porchv1alpha2.PackageUpgradeSpec{
					OldUpstream:    porchv1alpha2.PackageRevisionRef{Name: "upstream.pkg.v1"},
					NewUpstream:    porchv1alpha2.PackageRevisionRef{Name: "upstream.pkg.v2"},
					CurrentPackage: porchv1alpha2.PackageRevisionRef{Name: "downstream.pkg.v1"},
				},
			},
		},
	}

	_, err := r.runSourceAction(context.Background(), pr)
	assert.ErrorContains(t, err, "new upstream")
	assert.ErrorContains(t, err, "must be published")
}

func TestApplySourceUpgradeCurrentPackageNotFound(t *testing.T) {
	mc := mockclient.NewMockClient(t)
	// The current package is looked up first, so the upstreams are never looked up.
	mc.EXPECT().Get(mock.Anything, client.ObjectKey{Namespace: "default", Name: "downstream.pkg.v1"}, &porchv1alpha2.PackageRevision{}).
		Return(assert.AnError)

	r := &PackageRevisionReconciler{Client: mc}

	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "downstream.pkg.v2", Namespace: "default"},
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "pkg",
			RepositoryName: "downstream",
			Source: &porchv1alpha2.PackageSource{
				Upgrade: &porchv1alpha2.PackageUpgradeSpec{
					OldUpstream:    porchv1alpha2.PackageRevisionRef{Name: "upstream.pkg.v1"},
					NewUpstream:    porchv1alpha2.PackageRevisionRef{Name: "upstream.pkg.v2"},
					CurrentPackage: porchv1alpha2.PackageRevisionRef{Name: "downstream.pkg.v1"},
				},
			},
		},
	}

	_, err := r.runSourceAction(context.Background(), pr)
	assert.ErrorContains(t, err, "current package")
	assert.ErrorContains(t, err, "failed to get package")
}

func TestApplySourceUpgradeReadResourcesError(t *testing.T) {
	ctx := context.Background()

	mc := mockclient.NewMockClient(t)
	for _, name := range []string{"upstream.pkg.v1", "upstream.pkg.v2"} {
		mc.EXPECT().Get(mock.Anything, client.ObjectKey{Namespace: "default", Name: name}, &porchv1alpha2.PackageRevision{}).
			RunAndReturn(func(_ context.Context, k client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
				pr := obj.(*porchv1alpha2.PackageRevision)
				pr.Name = k.Name
				pr.Namespace = "default"
				pr.Spec.RepositoryName = "upstream"
				pr.Spec.PackageName = "pkg"
				pr.Spec.WorkspaceName = "v1"
				pr.Spec.Lifecycle = porchv1alpha2.PackageRevisionLifecyclePublished
				return nil
			})
	}

	mockCache := mockrepository.NewMockPackageContentAccess(t)
	expectReadableCurrentPackage(t, mc, mockCache)
	mockCache.EXPECT().GetPackageContent(ctx,
		key.RepositoryKey{Namespace: "default", Name: "upstream"}, "pkg", "v1",
	).Return(nil, assert.AnError)

	r := &PackageRevisionReconciler{Client: mc, ContentAccess: mockCache}

	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "downstream.pkg.v2", Namespace: "default"},
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "pkg",
			RepositoryName: "downstream",
			Source: &porchv1alpha2.PackageSource{
				Upgrade: &porchv1alpha2.PackageUpgradeSpec{
					OldUpstream:    porchv1alpha2.PackageRevisionRef{Name: "upstream.pkg.v1"},
					NewUpstream:    porchv1alpha2.PackageRevisionRef{Name: "upstream.pkg.v2"},
					CurrentPackage: porchv1alpha2.PackageRevisionRef{Name: "downstream.pkg.v1"},
				},
			},
		},
	}

	_, err := r.runSourceAction(ctx, pr)
	assert.ErrorContains(t, err, "failed to read old upstream resources")
}

func TestApplySourceUpgradeGetLockError(t *testing.T) {
	ctx := context.Background()

	mc := mockclient.NewMockClient(t)
	mc.EXPECT().Get(mock.Anything, client.ObjectKey{Namespace: "default", Name: "upstream.pkg.v1"}, &porchv1alpha2.PackageRevision{}).
		RunAndReturn(func(_ context.Context, k client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
			pr := obj.(*porchv1alpha2.PackageRevision)
			pr.Name = k.Name
			pr.Namespace = "default"
			pr.Spec.PackageName = "pkg"
			pr.Spec.RepositoryName = "upstream"
			pr.Spec.WorkspaceName = "v1"
			pr.Spec.Lifecycle = porchv1alpha2.PackageRevisionLifecyclePublished
			return nil
		})
	mc.EXPECT().Get(mock.Anything, client.ObjectKey{Namespace: "default", Name: "upstream.pkg.v2"}, &porchv1alpha2.PackageRevision{}).
		RunAndReturn(func(_ context.Context, k client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
			pr := obj.(*porchv1alpha2.PackageRevision)
			pr.Name = k.Name
			pr.Namespace = "default"
			pr.Spec.PackageName = "pkg"
			pr.Spec.RepositoryName = "upstream"
			pr.Spec.WorkspaceName = "v2"
			pr.Spec.Lifecycle = porchv1alpha2.PackageRevisionLifecyclePublished
			return nil
		})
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

	kptfileContent := "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: pkg\n"

	oldContent := mockrepository.NewMockPackageContent(t)
	oldContent.EXPECT().GetResourceContents(ctx).Return(map[string]string{"Kptfile": kptfileContent}, nil)

	// newUpstream content — GetResourceContents succeeds, GetLock fails.
	newContent := mockrepository.NewMockPackageContent(t)
	newContent.EXPECT().GetResourceContents(ctx).Return(map[string]string{"Kptfile": kptfileContent}, nil)
	newContent.EXPECT().GetLock(ctx).Return(kptfilev1.Upstream{}, kptfilev1.Locator{}, assert.AnError)

	currentContent := mockrepository.NewMockPackageContent(t)
	currentContent.EXPECT().GetResourceContents(ctx).Return(map[string]string{"Kptfile": kptfileContent}, nil)

	mockCache := mockrepository.NewMockPackageContentAccess(t)
	mockCache.EXPECT().GetPackageContent(ctx,
		key.RepositoryKey{Namespace: "default", Name: "upstream"}, "pkg", "v1",
	).Return(oldContent, nil)
	mockCache.EXPECT().GetPackageContent(ctx,
		key.RepositoryKey{Namespace: "default", Name: "upstream"}, "pkg", "v2",
	).Return(newContent, nil)
	mockCache.EXPECT().GetPackageContent(ctx,
		key.RepositoryKey{Namespace: "default", Name: "downstream"}, "pkg", "v1",
	).Return(currentContent, nil)

	r := &PackageRevisionReconciler{Client: mc, ContentAccess: mockCache}

	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "downstream.pkg.v2", Namespace: "default"},
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "pkg",
			RepositoryName: "downstream",
			WorkspaceName:  "v2",
			Source: &porchv1alpha2.PackageSource{
				Upgrade: &porchv1alpha2.PackageUpgradeSpec{
					OldUpstream:    porchv1alpha2.PackageRevisionRef{Name: "upstream.pkg.v1"},
					NewUpstream:    porchv1alpha2.PackageRevisionRef{Name: "upstream.pkg.v2"},
					CurrentPackage: porchv1alpha2.PackageRevisionRef{Name: "downstream.pkg.v1"},
				},
			},
		},
	}

	_, err := r.runSourceAction(ctx, pr)
	assert.ErrorContains(t, err, "failed to get new upstream lock")
}

func TestApplySourceUpgradeIdempotent(t *testing.T) {
	r := &PackageRevisionReconciler{}
	pr := &porchv1alpha2.PackageRevision{
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName: "pkg",
			Source: &porchv1alpha2.PackageSource{
				Upgrade: &porchv1alpha2.PackageUpgradeSpec{
					OldUpstream:    porchv1alpha2.PackageRevisionRef{Name: "upstream.pkg.v1"},
					NewUpstream:    porchv1alpha2.PackageRevisionRef{Name: "upstream.pkg.v2"},
					CurrentPackage: porchv1alpha2.PackageRevisionRef{Name: "downstream.pkg.v1"},
				},
			},
		},
		Status: porchv1alpha2.PackageRevisionStatus{
			CreationSource: "upgrade",
		},
	}

	source, cloneFunction := r.selectPackageSourceAction(pr)
	assert.Equal(t, "no-op", source)
	expectedFunction := prResourceOperation(noOp)
	assert.Equal(t, fmt.Sprintf("%#v", expectedFunction), fmt.Sprintf("%#v", cloneFunction))

	resources, err := r.runSourceAction(context.Background(), pr)

	assert.NoError(t, err)
	assert.Nil(t, resources)
}

func TestStripKptfileStatus(t *testing.T) {
	kfWithStatus := `apiVersion: kpt.dev/v1
kind: Kptfile
metadata:
  name: pkg
status:
  conditions:
  - type: Rendered
    status: "True"
    reason: Rendered
`
	resources := map[string]string{"Kptfile": kfWithStatus, "other.yaml": "data"}
	stripKptfileStatus(resources)

	assert.NotContains(t, resources["Kptfile"], "status:")
	assert.NotContains(t, resources["Kptfile"], "Rendered")
	assert.Contains(t, resources["Kptfile"], "name: pkg")
	assert.Equal(t, "data", resources["other.yaml"])
}

func TestStripKptfileStatusNoKptfile(t *testing.T) {
	resources := map[string]string{"other.yaml": "data"}
	stripKptfileStatus(resources)
	assert.Equal(t, "data", resources["other.yaml"])
}

func TestStripKptfileStatusNoStatus(t *testing.T) {
	kf := `apiVersion: kpt.dev/v1
kind: Kptfile
metadata:
  name: pkg
`
	resources := map[string]string{"Kptfile": kf}
	stripKptfileStatus(resources)
	assert.Equal(t, kf, resources["Kptfile"])
}

func TestStripKptfileStatusMalformed(t *testing.T) {
	resources := map[string]string{"Kptfile": "not: valid: yaml: ["}
	stripKptfileStatus(resources)
	assert.Equal(t, "not: valid: yaml: [", resources["Kptfile"])
}

func TestCopyResources(t *testing.T) {
	src := map[string]string{"a": "1", "b": "2"}
	dst := copyResources(src)

	assert.Equal(t, src, dst)
	dst["a"] = "modified"
	assert.Equal(t, "1", src["a"], "original should not be modified")
}

// runSourceAction runs the action selected for pr.Spec.Source, as reconcileSource does,
// and returns the resulting resources. It returns nil, nil when there is no source to apply.
func (r *PackageRevisionReconciler) runSourceAction(ctx context.Context, pr *porchv1alpha2.PackageRevision) (map[string]string, error) {
	_, action := r.selectPackageSourceAction(pr)
	if action == nil {
		return nil, fmt.Errorf("source has no fields set")
	}
	return action(ctx, pr)
}

func TestReconcileInitSource(t *testing.T) {
	ctx := t.Context()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-pr", Namespace: "default"}}

	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: readyObjectMeta("test-pr", "default", "my-repo"),
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "my-pkg",
			RepositoryName: "my-repo",
			WorkspaceName:  "ws-1",
			Lifecycle:      porchv1alpha2.PackageRevisionLifecycleDraft,
			Source: &porchv1alpha2.PackageSource{
				Init: &porchv1alpha2.PackageInitSpec{
					Description: "test package",
				},
			},
		},
		// No CreationSource — triggers source execution
	}

	// Track the CreationSource that updateStatus has persisted so the
	// updateStatusWithRetry readback reflects it. updateStatusWithRetry loops
	// until the readback shows the landed CreationSource, so the Get must return
	// the value captured by the status Patch — otherwise the retry spins until
	// the transient-error deadline (the stuck-draft retry we added).
	var persistedCreationSource string

	mockClient := mockclient.NewMockClient(t)
	mockClient.EXPECT().Get(mock.Anything, req.NamespacedName, mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Run(func(_ context.Context, _ types.NamespacedName, obj client.Object, _ ...client.GetOption) {
			*obj.(*porchv1alpha2.PackageRevision) = *pr
			// Reflect any status already persisted via updateStatus so the
			// readback inside updateStatusWithRetry sees the landed value.
			obj.(*porchv1alpha2.PackageRevision).Status.CreationSource = persistedCreationSource
		}).Return(nil)
	expectRepoGet(mockClient, "default", "my-repo", true)

	mockDraft := &fakeDraftSlim{}

	mockCache := mockrepository.NewMockPackageContentAccess(t)
	mockCache.EXPECT().CreateNewDraft(mock.Anything, key.RepositoryKey{Namespace: "default", Name: "my-repo"}, "my-pkg", "ws-1", "Draft").Return(mockDraft, nil)
	mockCache.EXPECT().CloseDraft(mock.Anything, key.RepositoryKey{Namespace: "default", Name: "my-repo"}, mockDraft, 0).Return(nil)

	// After CloseDraft, reconcileSource reads back the content for lock info
	mockContentAfterInit := mockrepository.NewMockPackageContent(t)
	mockContentAfterInit.EXPECT().Lifecycle(mock.Anything).Return("Draft").Maybe()
	setupMockContentDefaults(mockContentAfterInit)
	mockCache.EXPECT().GetPackageContent(mock.Anything, key.RepositoryKey{Namespace: "default", Name: "my-repo"}, "my-pkg", "ws-1").Return(mockContentAfterInit, nil)

	// Expect SSA status patches: updateStatus (Ready) then updateRenderStatus (Rendered).
	// Capture the CreationSource from the patch so the readback Get above can mirror it.
	mockStatusWriter := mockclient.NewMockSubResourceWriter(t)
	var statusPatches []porchv1alpha2.PackageRevisionStatus
	mockStatusWriter.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything, mock.Anything, mock.Anything).
		Run(func(_ context.Context, obj client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) {
			st := obj.(*porchv1alpha2.PackageRevision).Status
			statusPatches = append(statusPatches, st)
			if st.CreationSource != "" {
				persistedCreationSource = st.CreationSource
			}
		}).Return(nil).Maybe()
	mockClient.EXPECT().Status().Return(mockStatusWriter).Maybe()

	// The latest-revision label is already present (readyObjectMeta), so the
	// top-of-Reconcile backfill is a no-op and performs no label Patch.

	r := newTestReconciler(t, mockClient, mockCache)
	result, err := r.Reconcile(ctx, req)

	assert.NoError(t, err)
	// After the draft is closed the controller requeues with a delay so the render
	// step is reliably retried (a bare Requeue can be dropped from the workqueue
	// under load, leaving the package stuck "awaiting render").
	assert.Equal(t, ctrl.Result{RequeueAfter: reconciledRetryInterval}, result)

	// Verify init created a Kptfile
	assert.Contains(t, mockDraft.resources, "Kptfile")
	assert.Equal(t, "init", mockDraft.commitMsg)

	// First patch: updateStatus with Ready=False/Pending and creationSource
	require.GreaterOrEqual(t, len(statusPatches), 1)
	assert.Equal(t, "init", statusPatches[0].CreationSource)
	var readyCond metav1.Condition
	for _, c := range statusPatches[0].Conditions {
		if c.Type == porchv1alpha2.ConditionReady {
			readyCond = c
		}
	}
	assert.Equal(t, metav1.ConditionFalse, readyCond.Status)
	assert.Equal(t, porchv1alpha2.ReasonPending, readyCond.Reason)
}

func TestReconcileInitSourceAlreadyCreated(t *testing.T) {
	ctx := t.Context()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-pr", Namespace: "default"}}

	// CreationSource already set — source execution should be skipped
	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: readyObjectMeta("test-pr", "default", "my-repo"),
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "my-pkg",
			RepositoryName: "my-repo",
			WorkspaceName:  "ws-1",
			Lifecycle:      porchv1alpha2.PackageRevisionLifecycleDraft,
			Source: &porchv1alpha2.PackageSource{
				Init: &porchv1alpha2.PackageInitSpec{Description: "test"},
			},
		},
		Status: porchv1alpha2.PackageRevisionStatus{
			CreationSource: "init",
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
	// No CreateNewDraft expected — source already applied
	mockCache.EXPECT().GetPackageContent(mock.Anything, mock.Anything, "my-pkg", "ws-1").Return(mockContent, nil)

	mockStatusWriter := mockclient.NewMockSubResourceWriter(t)
	mockStatusWriter.EXPECT().Patch(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)
	mockClient.EXPECT().Status().Return(mockStatusWriter)

	r := newTestReconciler(t, mockClient, mockCache)
	result, err := r.Reconcile(ctx, req)

	assert.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, result)
}

func TestReconcileInitSourceCreateDraftFails(t *testing.T) {
	ctx := t.Context()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-pr", Namespace: "default"}}

	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: readyObjectMeta("test-pr", "default", "my-repo"),
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "my-pkg",
			RepositoryName: "my-repo",
			WorkspaceName:  "ws-1",
			Lifecycle:      porchv1alpha2.PackageRevisionLifecycleDraft,
			Source: &porchv1alpha2.PackageSource{
				Init: &porchv1alpha2.PackageInitSpec{Description: "test"},
			},
		},
	}

	mockClient := mockclient.NewMockClient(t)
	mockClient.EXPECT().Get(mock.Anything, req.NamespacedName, mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Run(func(_ context.Context, _ types.NamespacedName, obj client.Object, _ ...client.GetOption) {
			*obj.(*porchv1alpha2.PackageRevision) = *pr
		}).Return(nil)
	expectRepoGet(mockClient, "default", "my-repo", true)

	mockCache := mockrepository.NewMockPackageContentAccess(t)
	mockCache.EXPECT().CreateNewDraft(mock.Anything, mock.Anything, "my-pkg", "ws-1", "Draft").
		Return(nil, errors.New("repo not found"))

	mockStatusWriter := mockclient.NewMockSubResourceWriter(t)
	// Ready and Rendered are written by different field managers, in separate patches.
	var applied []metav1.Condition
	owners := map[string]client.FieldOwner{}
	mockStatusWriter.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything, mock.Anything, mock.Anything).
		Run(func(_ context.Context, obj client.Object, _ client.Patch, opts ...client.SubResourcePatchOption) {
			pr := obj.(*porchv1alpha2.PackageRevision)
			// Each field manager writes its own condition in a separate patch.
			assert.Len(t, pr.Status.Conditions, 1)

			var owner client.FieldOwner
			for _, o := range opts {
				if fo, ok := o.(client.FieldOwner); ok {
					owner = fo
				}
			}
			for _, c := range pr.Status.Conditions {
				applied = append(applied, c)
				owners[c.Type] = owner
			}
		}).Return(nil)
	mockClient.EXPECT().Status().Return(mockStatusWriter)

	r := newTestReconciler(t, mockClient, mockCache)
	result, err := r.Reconcile(ctx, req)

	assert.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, result)
	// Should have both Ready=False and Rendered=False
	require.Len(t, applied, 2)

	// Order of applying the conditions is specially important for Rendered and Ready
	require.Equal(t, porchv1alpha2.ConditionRendered, applied[0].Type, "Condition \"Rendered\" should be applied first")
	require.Equal(t, porchv1alpha2.ConditionReady, applied[1].Type, "Condition \"Ready\" should be applied second")

	for _, c := range applied {
		assert.Equal(t, metav1.ConditionFalse, c.Status)
		assert.Equal(t, porchv1alpha2.ReasonFailed, c.Reason)
		assert.Contains(t, c.Message, "repo not found")
	}
	// Each condition is written only by the field manager that owns it, so a later
	// apply carrying only Ready cannot strip fields from Rendered.
	assert.Equal(t, client.FieldOwner(fieldManagerPRController), owners[porchv1alpha2.ConditionReady])
	assert.Equal(t, client.FieldOwner(fieldManagerPRControllerRender), owners[porchv1alpha2.ConditionRendered])
}

func TestSourceFailureDoesNotWriteCreationSource(t *testing.T) {
	// A failed source operation must not write CreationSource — doing so would
	// permanently prevent applySource from retrying on the next reconcile.
	ctx := t.Context()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-pr", Namespace: "default"}}

	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: readyObjectMeta("test-pr", "default", "my-repo"),
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "my-pkg",
			RepositoryName: "my-repo",
			WorkspaceName:  "ws-1",
			Lifecycle:      porchv1alpha2.PackageRevisionLifecycleDraft,
			Source: &porchv1alpha2.PackageSource{
				Init: &porchv1alpha2.PackageInitSpec{Description: "test"},
			},
		},
		// No CreationSource — triggers source execution
	}

	mockClient := mockclient.NewMockClient(t)
	mockClient.EXPECT().Get(mock.Anything, req.NamespacedName, mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Run(func(_ context.Context, _ types.NamespacedName, obj client.Object, _ ...client.GetOption) {
			*obj.(*porchv1alpha2.PackageRevision) = *pr
		}).Return(nil)
	expectRepoGet(mockClient, "default", "my-repo", true)

	mockCache := mockrepository.NewMockPackageContentAccess(t)
	mockCache.EXPECT().CreateNewDraft(mock.Anything, mock.Anything, "my-pkg", "ws-1", "Draft").
		Return(nil, errors.New("transient error"))

	var capturedStatus porchv1alpha2.PackageRevisionStatus
	mockStatusWriter := mockclient.NewMockSubResourceWriter(t)
	mockStatusWriter.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything, mock.Anything, mock.Anything).
		Run(func(_ context.Context, obj client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) {
			capturedStatus = obj.(*porchv1alpha2.PackageRevision).Status
		}).Return(nil)
	mockClient.EXPECT().Status().Return(mockStatusWriter)

	r := newTestReconciler(t, mockClient, mockCache)
	_, err := r.Reconcile(ctx, req)

	assert.NoError(t, err)
	// CreationSource must remain empty so applySource retries on the next reconcile.
	assert.Empty(t, capturedStatus.CreationSource)
}

func TestSourceSuccessDoesNotWriteSubpackageHash(t *testing.T) {
	// A successful source (init/clone/copy/upgrade) operation must not write
	// LastSubpackageOperationHash — doing so would cause shouldSkipSubpackageOperation
	// to skip a pending subpackage operation before it runs.
	ctx := t.Context()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-pr", Namespace: "default"}}

	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: readyObjectMeta("test-pr", "default", "my-repo"),
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "my-pkg",
			RepositoryName: "my-repo",
			WorkspaceName:  "ws-1",
			Lifecycle:      porchv1alpha2.PackageRevisionLifecycleDraft,
			Source: &porchv1alpha2.PackageSource{
				Init: &porchv1alpha2.PackageInitSpec{Description: "test"},
			},
			SubpackageOperation: &porchv1alpha2.SubpackageOperation{
				SubpackageDir: "my-subpkg",
				CloneFrom: &porchv1alpha2.UpstreamPackage{
					UpstreamRef: &porchv1alpha2.PackageRevisionRef{Name: "my-repo.upstream-pkg.v1"},
				},
			},
		},
		// No CreationSource — triggers source execution
	}

	mockDraft := &fakeDraftSlim{}

	mockClient := mockclient.NewMockClient(t)
	mockClient.EXPECT().Get(mock.Anything, req.NamespacedName, mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Run(func(_ context.Context, _ types.NamespacedName, obj client.Object, _ ...client.GetOption) {
			*obj.(*porchv1alpha2.PackageRevision) = *pr
		}).Return(nil).Once()
	expectRepoGet(mockClient, "default", "my-repo", true)

	mockCache := mockrepository.NewMockPackageContentAccess(t)
	mockCache.EXPECT().CreateNewDraft(mock.Anything, mock.Anything, "my-pkg", "ws-1", "Draft").Return(mockDraft, nil)
	mockCache.EXPECT().CloseDraft(mock.Anything, mock.Anything, mockDraft, 0).Return(nil)

	mockContent := mockrepository.NewMockPackageContent(t)
	mockContent.EXPECT().Lifecycle(mock.Anything).Return("Draft").Maybe()
	setupMockContentDefaults(mockContent)
	mockCache.EXPECT().GetPackageContent(mock.Anything, mock.Anything, "my-pkg", "ws-1").Return(mockContent, nil)

	var capturedStatus porchv1alpha2.PackageRevisionStatus
	mockStatusWriter := mockclient.NewMockSubResourceWriter(t)
	mockStatusWriter.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything, mock.Anything, mock.Anything).
		Run(func(_ context.Context, obj client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) {
			s := obj.(*porchv1alpha2.PackageRevision).Status
			if s.CreationSource != "" {
				capturedStatus = s
			}
		}).Return(nil).Times(2)
	mockClient.EXPECT().Status().Return(mockStatusWriter).Times(2)

	// updateStatusWithRetry Get — return PR with CreationSource set to confirm patch landed.
	mockClient.EXPECT().Get(mock.Anything, types.NamespacedName{Name: "test-pr", Namespace: "default"}, mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Run(func(_ context.Context, _ types.NamespacedName, obj client.Object, _ ...client.GetOption) {
			obj.(*porchv1alpha2.PackageRevision).Status.CreationSource = "init"
		}).Return(nil)

	// The latest-revision label is already present (readyObjectMeta), so the
	// top-of-Reconcile backfill is a no-op and performs no label Patch.

	r := newTestReconciler(t, mockClient, mockCache)
	_, err := r.Reconcile(ctx, req)

	assert.NoError(t, err)
	assert.Equal(t, "init", capturedStatus.CreationSource)
	// LastSubpackageOperationHash must not be written by a source operation.
	assert.Empty(t, capturedStatus.LastSubpackageOperationHash)
}

func TestReconcileSourceUpdateResourcesFails(t *testing.T) {
	ctx := t.Context()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-pr", Namespace: "default"}}

	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: readyObjectMeta("test-pr", "default", "my-repo"),
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "my-pkg",
			RepositoryName: "my-repo",
			WorkspaceName:  "ws-1",
			Lifecycle:      porchv1alpha2.PackageRevisionLifecycleDraft,
			Source:         &porchv1alpha2.PackageSource{Init: &porchv1alpha2.PackageInitSpec{}},
		},
	}

	mockClient := mockclient.NewMockClient(t)
	mockClient.EXPECT().Get(mock.Anything, req.NamespacedName, mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Run(func(_ context.Context, _ types.NamespacedName, obj client.Object, _ ...client.GetOption) {
			*obj.(*porchv1alpha2.PackageRevision) = *pr
		}).Return(nil)
	expectRepoGet(mockClient, "default", "my-repo", true)

	badDraft := &fakeDraftSlim{updateErr: errors.New("write failed")}
	mockCache := mockrepository.NewMockPackageContentAccess(t)
	mockCache.EXPECT().CreateNewDraft(mock.Anything, mock.Anything, "my-pkg", "ws-1", "Draft").Return(badDraft, nil)

	mockStatusWriter := mockclient.NewMockSubResourceWriter(t)
	mockStatusWriter.EXPECT().Patch(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)
	mockClient.EXPECT().Status().Return(mockStatusWriter)

	r := newTestReconciler(t, mockClient, mockCache)
	result, err := r.Reconcile(ctx, req)

	assert.NoError(t, err) // error handled internally, status updated
	assert.Equal(t, ctrl.Result{}, result)
}

func TestReconcileSourceCloseDraftFails(t *testing.T) {
	ctx := t.Context()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-pr", Namespace: "default"}}

	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: readyObjectMeta("test-pr", "default", "my-repo"),
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "my-pkg",
			RepositoryName: "my-repo",
			WorkspaceName:  "ws-1",
			Lifecycle:      porchv1alpha2.PackageRevisionLifecycleDraft,
			Source:         &porchv1alpha2.PackageSource{Init: &porchv1alpha2.PackageInitSpec{}},
		},
	}

	mockClient := mockclient.NewMockClient(t)
	mockClient.EXPECT().Get(mock.Anything, req.NamespacedName, mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Run(func(_ context.Context, _ types.NamespacedName, obj client.Object, _ ...client.GetOption) {
			*obj.(*porchv1alpha2.PackageRevision) = *pr
		}).Return(nil)
	expectRepoGet(mockClient, "default", "my-repo", true)

	mockDraft := &fakeDraftSlim{}
	mockCache := mockrepository.NewMockPackageContentAccess(t)
	mockCache.EXPECT().CreateNewDraft(mock.Anything, mock.Anything, "my-pkg", "ws-1", "Draft").Return(mockDraft, nil)
	mockCache.EXPECT().CloseDraft(mock.Anything, mock.Anything, mockDraft, 0).Return(errors.New("git push failed"))

	mockStatusWriter := mockclient.NewMockSubResourceWriter(t)
	mockStatusWriter.EXPECT().Patch(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)
	mockClient.EXPECT().Status().Return(mockStatusWriter)

	r := newTestReconciler(t, mockClient, mockCache)
	result, err := r.Reconcile(ctx, req)

	assert.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, result)
}

func TestVerifyRepoMigrated(t *testing.T) {
	repoKey := key.RepositoryKey{Namespace: "default", Name: "my-repo"}
	getRepo := func(annotated bool) func(context.Context, types.NamespacedName, client.Object, ...client.GetOption) {
		return func(_ context.Context, _ types.NamespacedName, obj client.Object, _ ...client.GetOption) {
			repo := configapi.Repository{ObjectMeta: metav1.ObjectMeta{Name: "my-repo", Namespace: "default"}}
			if annotated {
				repo.Annotations = map[string]string{configapi.AnnotationKeyV1Alpha2Migration: configapi.AnnotationValueMigrationEnabled}
			}
			*obj.(*configapi.Repository) = repo
		}
	}

	tests := []struct {
		name        string
		run         func(context.Context, types.NamespacedName, client.Object, ...client.GetOption)
		getErr      error
		errContains string // "" means no error expected
	}{
		{name: "migrated repo passes", run: getRepo(true)},
		{name: "non-migrated repo rejected", run: getRepo(false), errContains: "not enabled for v1alpha2"},
		{name: "repo lookup error", getErr: apierrors.NewNotFound(schema.GroupResource{}, "my-repo"), errContains: "get repository"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			mockClient := mockclient.NewMockClient(t)
			call := mockClient.EXPECT().Get(mock.Anything, types.NamespacedName{Namespace: "default", Name: "my-repo"}, mock.AnythingOfType("*v1alpha1.Repository"))
			if tt.run != nil {
				call.Run(tt.run)
			}
			call.Return(tt.getErr)

			r := newTestReconciler(t, mockClient, mockrepository.NewMockPackageContentAccess(t))
			err := r.verifyRepoMigrated(ctx, repoKey)
			if tt.errContains == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.errContains)
		})
	}
}

// TestReconcileSourceBlockedOnNonMigratedRepo verifies the defense-in-depth guard:
// if a v1alpha2 PR with a source reaches the controller on a repo lacking the
// migration annotation (e.g. webhook bypassed), source execution is skipped and
// the PR is marked failed — no draft is ever created.
func TestReconcileSourceBlockedOnNonMigratedRepo(t *testing.T) {
	ctx := t.Context()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-pr", Namespace: "default"}}

	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: readyObjectMeta("test-pr", "default", "my-repo"),
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "my-pkg",
			RepositoryName: "my-repo",
			WorkspaceName:  "ws-1",
			Lifecycle:      porchv1alpha2.PackageRevisionLifecycleDraft,
			Source:         &porchv1alpha2.PackageSource{Init: &porchv1alpha2.PackageInitSpec{}},
		},
		// No CreationSource — would trigger source execution if not blocked.
	}

	mockClient := mockclient.NewMockClient(t)
	mockClient.EXPECT().Get(mock.Anything, req.NamespacedName, mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Run(func(_ context.Context, _ types.NamespacedName, obj client.Object, _ ...client.GetOption) {
			*obj.(*porchv1alpha2.PackageRevision) = *pr
		}).Return(nil)
	// Repo has NO migration annotation.
	expectRepoGet(mockClient, "default", "my-repo", false)

	// Failed status is written; assert the message reflects the guard.
	mockStatusWriter := mockclient.NewMockSubResourceWriter(t)
	mockStatusWriter.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything, mock.Anything, mock.Anything).
		Run(func(_ context.Context, obj client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) {
			patched := obj.(*porchv1alpha2.PackageRevision)
			require.NotEmpty(t, patched.Status.Conditions)
			for _, c := range patched.Status.Conditions {
				assert.Equal(t, metav1.ConditionFalse, c.Status)
				assert.Contains(t, c.Message, "not enabled for v1alpha2",
					"failure message should reflect the migration guard, not an unrelated error")
			}
		}).Return(nil)
	mockClient.EXPECT().Status().Return(mockStatusWriter)

	// mockCache with NO expectations: CreateNewDraft must never be called.
	mockCache := mockrepository.NewMockPackageContentAccess(t)

	r := newTestReconciler(t, mockClient, mockCache)
	result, err := r.Reconcile(ctx, req)

	assert.NoError(t, err) // error handled internally via status
	assert.Equal(t, ctrl.Result{}, result)
}

// --- Subpackage operation tests ---

// TestReconcileSourceSkipsWithNoSideEffects verifies that reconcileSource returns
// (nil, nil) without touching the client or the content cache when there is no source
// to apply. Both mocks have no expectations, so any call fails the test.
func TestReconcileSourceSkipsWithNoSideEffects(t *testing.T) {
	tests := map[string]*porchv1alpha2.PackageSource{
		"creation source already recorded": {Init: &porchv1alpha2.PackageInitSpec{}},
		"no source":                        nil,
	}
	for name, source := range tests {
		t.Run(name, func(t *testing.T) {
			pr := &porchv1alpha2.PackageRevision{
				ObjectMeta: readyObjectMeta("test-pr", "default", "my-repo"),
				Spec: porchv1alpha2.PackageRevisionSpec{
					PackageName:    "my-pkg",
					RepositoryName: "my-repo",
					WorkspaceName:  "ws-1",
					Lifecycle:      porchv1alpha2.PackageRevisionLifecycleDraft,
					Source:         source,
				},
			}
			if source != nil {
				pr.Status.CreationSource = "init"
			}

			r := newTestReconciler(t, mockclient.NewMockClient(t), mockrepository.NewMockPackageContentAccess(t))
			result, err := r.reconcileSource(t.Context(), pr, testRepoKey)

			assert.NoError(t, err)
			assert.Nil(t, result)
		})
	}
}

// TestReconcileSourceEmptySourceFails verifies that a source with no fields set (which
// the CRD's CEL rule should reject, but could arrive if validation is bypassed or a new
// source type is missing from selectPackageSourceAction) is marked failed without
// creating a draft.
func TestReconcileSourceEmptySourceFails(t *testing.T) {
	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: readyObjectMeta("test-pr", "default", "my-repo"),
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "my-pkg",
			RepositoryName: "my-repo",
			WorkspaceName:  "ws-1",
			Lifecycle:      porchv1alpha2.PackageRevisionLifecycleDraft,
			Source:         &porchv1alpha2.PackageSource{},
		},
	}

	mockClient := mockclient.NewMockClient(t)
	expectRepoGet(mockClient, "default", "my-repo", true)
	mockStatusWriter := mockclient.NewMockSubResourceWriter(t)
	mockStatusWriter.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything, mock.Anything, mock.Anything).
		Run(func(_ context.Context, obj client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) {
			patched := obj.(*porchv1alpha2.PackageRevision)
			require.NotEmpty(t, patched.Status.Conditions)
			for _, c := range patched.Status.Conditions {
				assert.Equal(t, metav1.ConditionFalse, c.Status)
				assert.Contains(t, c.Message, "source has no fields set")
			}
		}).Return(nil)
	mockClient.EXPECT().Status().Return(mockStatusWriter)

	// No cache expectations: CreateNewDraft must never be called.
	r := newTestReconciler(t, mockClient, mockrepository.NewMockPackageContentAccess(t))
	result, err := r.reconcileSource(t.Context(), pr, testRepoKey)

	assert.Error(t, err)
	assert.Nil(t, result)
	assert.Empty(t, pr.Status.CreationSource)
}
