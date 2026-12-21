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

	kptfilev1 "github.com/kptdev/kpt/api/kptfile/v1"
	"github.com/kptdev/porch/api/porch/key"
	porchv1alpha1 "github.com/kptdev/porch/api/porch/v1alpha1"
	porchv1alpha2 "github.com/kptdev/porch/api/porch/v1alpha2"
	configapi "github.com/kptdev/porch/api/porchconfig/v1alpha1"
	"github.com/kptdev/porch/pkg/repository"
	"github.com/kptdev/porch/pkg/util/selector"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	mockclient "github.com/kptdev/porch/test/mockery/mocks/external/sigs.k8s.io/controller-runtime/pkg/client"
)

// --- Test helpers ---

func newTestRepo() *configapi.Repository {
	return &configapi.Repository{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "my-repo",
			Namespace: "default",
			UID:       types.UID("repo-uid"),
		},
		Spec: configapi.RepositorySpec{Deployment: true},
	}
}

func newFakePkgRev(pkg, workspace string, lifecycle porchv1alpha2.PackageRevisionLifecycle) *fakePackageRevision {
	return &fakePackageRevision{
		key: key.PackageRevisionKey{
			PkgKey: key.PackageKey{
				RepoKey: key.RepositoryKey{Namespace: "default", Name: "my-repo"},
				Package: pkg,
			},
			WorkspaceName: workspace,
		},
		lifecycle: porchv1alpha1.PackageRevisionLifecycle(lifecycle),
		kptfile:   kptfilev1.KptFile{},
	}
}

// mockListReturning sets up a mock List that populates the result with the given PackageRevisions.
func mockListReturning(m *mockclient.MockClient, items []porchv1alpha2.PackageRevision) {
	m.EXPECT().List(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevisionList"), mock.Anything, mock.Anything).
		Run(func(_ context.Context, list client.ObjectList, _ ...client.ListOption) {
			list.(*porchv1alpha2.PackageRevisionList).Items = items
		}).Return(nil)
}

// mockApplySuccess sets up mock expectations for a successful SSA apply (Patch + Status().Patch).
func mockApplySuccess(t *testing.T, m *mockclient.MockClient) {
	t.Helper()
	m.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything, mock.Anything, mock.Anything).Return(nil)
	sw := mockclient.NewMockSubResourceWriter(t)
	m.EXPECT().Status().Return(sw)
	sw.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything, mock.Anything, mock.Anything).Return(nil)
}

// --- fakePackageRevision ---

// fakePackageRevision implements repository.PackageRevision and the optional
// GetCommitInfo/IsLatestRevision interfaces for testing.
type fakePackageRevision struct {
	key          key.PackageRevisionKey
	lifecycle    porchv1alpha1.PackageRevisionLifecycle
	kptfile      kptfilev1.KptFile
	kptfileErr   error
	upstreamLock kptfilev1.Locator
	selfLock     kptfilev1.Locator
	commitTime   time.Time
	commitAuthor string
	isLatest     bool
	resources    map[string]string
	meta         metav1.ObjectMeta
}

func (f *fakePackageRevision) KubeObjectNamespace() string                          { return f.key.RKey().Namespace }
func (f *fakePackageRevision) KubeObjectName() string                               { return key.ComposePkgRevObjName(f.key) }
func (f *fakePackageRevision) Key() key.PackageRevisionKey                          { return f.key }
func (f *fakePackageRevision) UID() types.UID                                       { return "" }
func (f *fakePackageRevision) ResourceVersion() string                              { return "" }
func (f *fakePackageRevision) GetMeta() metav1.ObjectMeta                           { return f.meta }
func (f *fakePackageRevision) SetMeta(_ context.Context, _ metav1.ObjectMeta) error { return nil }
func (f *fakePackageRevision) Lifecycle(_ context.Context) porchv1alpha1.PackageRevisionLifecycle {
	return f.lifecycle
}
func (f *fakePackageRevision) UpdateLifecycle(_ context.Context, _ porchv1alpha1.PackageRevisionLifecycle) error {
	return nil
}
func (f *fakePackageRevision) GetPackageRevision(_ context.Context) (*porchv1alpha1.PackageRevision, error) {
	return nil, nil
}
func (f *fakePackageRevision) GetResources(_ context.Context) (*porchv1alpha1.PackageRevisionResources, error) {
	if f.resources != nil {
		return &porchv1alpha1.PackageRevisionResources{
			Spec: porchv1alpha1.PackageRevisionResourcesSpec{
				Resources: f.resources,
			},
		}, nil
	}
	return nil, nil
}
func (f *fakePackageRevision) GetFilteredResources(ctx context.Context, _ selector.PRRGet) (*porchv1alpha1.PackageRevisionResources, error) {
	return f.GetResources(ctx)
}
func (f *fakePackageRevision) GetUpstreamLock(_ context.Context) (kptfilev1.Upstream, kptfilev1.Locator, error) {
	return kptfilev1.Upstream{}, f.upstreamLock, nil
}
func (f *fakePackageRevision) GetKptfile(_ context.Context) (kptfilev1.KptFile, error) {
	return f.kptfile, f.kptfileErr
}
func (f *fakePackageRevision) GetLock(_ context.Context) (kptfilev1.Upstream, kptfilev1.Locator, error) {
	return kptfilev1.Upstream{}, f.selfLock, nil
}
func (f *fakePackageRevision) ToMainPackageRevision(_ context.Context) repository.PackageRevision {
	return nil
}
func (f *fakePackageRevision) GetCommitInfo() (time.Time, string) {
	return f.commitTime, f.commitAuthor
}
func (f *fakePackageRevision) IsLatestRevision() bool { return f.isLatest }

// --- Tests: buildPackageRevision ---

func TestBuildPackageRevision(t *testing.T) {
	ctx := context.Background()
	repo := newTestRepo()

	t.Run("published with full metadata", func(t *testing.T) {
		pkgRev := newFakePkgRev("my-pkg", "v3", porchv1alpha2.PackageRevisionLifecyclePublished)
		pkgRev.key.PkgKey.Path = "path/to"
		pkgRev.key.Revision = 3
		pkgRev.commitTime = time.Date(2025, 6, 15, 10, 30, 0, 0, time.UTC)
		pkgRev.commitAuthor = "user@example.com"
		pkgRev.kptfile = kptfilev1.KptFile{
			Info: &kptfilev1.PackageInfo{
				ReadinessGates: []kptfilev1.ReadinessGate{{ConditionType: "Ready"}},
			},
			Status: &kptfilev1.Status{
				Conditions: []kptfilev1.Condition{
					{Type: "Ready", Status: kptfilev1.ConditionTrue, Reason: "AllGood"},
				},
			},
		}
		pkgRev.upstreamLock = kptfilev1.Locator{
			Type: kptfilev1.GitOrigin,
			Git:  &kptfilev1.GitLock{Repo: "https://github.com/upstream.git", Ref: "v1.0", Directory: "/", Commit: "abc"},
		}
		pkgRev.selfLock = kptfilev1.Locator{
			Type: kptfilev1.GitOrigin,
			Git:  &kptfilev1.GitLock{Repo: "https://github.com/self.git", Ref: "main", Directory: "path/to/my-pkg", Commit: "def"},
		}

		crd := buildPackageRevision(ctx, repo, pkgRev, true)

		// Metadata
		assert.Equal(t, "PackageRevision", crd.Kind)
		assert.Equal(t, porchv1alpha2.SchemeGroupVersion.Identifier(), crd.APIVersion)
		assert.Equal(t, "default", crd.Namespace)
		assert.Equal(t, repo.Name, crd.OwnerReferences[0].Name)
		assert.Equal(t, repo.UID, crd.OwnerReferences[0].UID)
		require.NotNil(t, crd.OwnerReferences[0].Controller)
		assert.True(t, *crd.OwnerReferences[0].Controller)
		require.NotNil(t, crd.OwnerReferences[0].BlockOwnerDeletion)
		assert.True(t, *crd.OwnerReferences[0].BlockOwnerDeletion)

		// Spec — repo-owned identity fields
		assert.Equal(t, "path/to/my-pkg", crd.Spec.PackageName)
		assert.Equal(t, "my-repo", crd.Spec.RepositoryName)
		assert.Equal(t, "v3", crd.Spec.WorkspaceName)

		// Spec — lifecycle determined from git state by repo controller
		assert.Equal(t, porchv1alpha2.PackageRevisionLifecyclePublished, crd.Spec.Lifecycle)
		// ReadinessGates and PackageMetadata omitted (applied separately via applySeedFields)
		assert.Nil(t, crd.Spec.ReadinessGates)

		// Status — repo-owned fields
		assert.True(t, crd.Status.Deployment)
		assert.Equal(t, "https://github.com/upstream.git", crd.Status.UpstreamLock.Git.Repo)
		assert.Equal(t, "https://github.com/self.git", crd.Status.SelfLock.Git.Repo)

		// Status — seed fields NOT included
		assert.Equal(t, 0, crd.Status.Revision)
		assert.Empty(t, crd.Status.PublishedBy)
		assert.Nil(t, crd.Status.PublishedAt)
		assert.Nil(t, crd.Status.PackageConditions)

		// Labels
		assert.Equal(t, "my-repo", crd.Labels[RepositoryLabel])
	})

	t.Run("draft has no publish metadata", func(t *testing.T) {
		pkgRev := newFakePkgRev("draft-pkg", "ws1", porchv1alpha2.PackageRevisionLifecycleDraft)

		crd := buildPackageRevision(ctx, repo, pkgRev, false)

		// Lifecycle is determined from git state by repo controller
		assert.Equal(t, porchv1alpha2.PackageRevisionLifecycleDraft, crd.Spec.Lifecycle)
		// Publish metadata not set for draft packages
		assert.Equal(t, 0, crd.Status.Revision)
		assert.Empty(t, crd.Status.PublishedBy)
		assert.Nil(t, crd.Status.PublishedAt)
	})

	t.Run("empty kptfile yields nil optional fields", func(t *testing.T) {
		pkgRev := newFakePkgRev("bare-pkg", "ws1", porchv1alpha2.PackageRevisionLifecycleDraft)

		crd := buildPackageRevision(ctx, repo, pkgRev, false)

		assert.Nil(t, crd.Spec.ReadinessGates)
		assert.Nil(t, crd.Spec.PackageMetadata)
		assert.Nil(t, crd.Status.PackageConditions)
		assert.Nil(t, crd.Status.UpstreamLock)
		assert.Nil(t, crd.Status.SelfLock)
	})

	t.Run("ResourcesSizeBytes calculated from resources", func(t *testing.T) {
		pkgRev := newFakePkgRev("sized-pkg", "ws1", porchv1alpha2.PackageRevisionLifecyclePublished)
		pkgRev.resources = map[string]string{
			"Kptfile": "abc",   // 3 bytes
			"cm.yaml": "defgh", // 5 bytes
			"ns.yaml": "ij",    // 2 bytes
		}

		crd := buildPackageRevision(ctx, repo, pkgRev, false)
		assert.Equal(t, int64(10), crd.Status.ResourcesSizeBytes)
	})

	t.Run("ResourcesSizeBytes zero when no resources", func(t *testing.T) {
		pkgRev := newFakePkgRev("empty-pkg", "ws1", porchv1alpha2.PackageRevisionLifecycleDraft)

		crd := buildPackageRevision(ctx, repo, pkgRev, false)
		assert.Equal(t, int64(0), crd.Status.ResourcesSizeBytes)
	})
}

// --- Tests: packageRevisionUpToDate ---

func TestPackageRevisionUpToDate(t *testing.T) {
	base := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{
			Labels: map[string]string{
				RepositoryLabel:                        "repo1",
				porchv1alpha2.LatestPackageRevisionKey: "false",
			},
		},
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName: "pkg1",
			Lifecycle:   porchv1alpha2.PackageRevisionLifecyclePublished,
		},
		Status: porchv1alpha2.PackageRevisionStatus{Revision: 1},
	}

	tests := []struct {
		name     string
		modify   func(*porchv1alpha2.PackageRevision)
		expected bool
	}{
		{name: "identical", modify: nil, expected: true},
		{name: "lifecycle changed - still up to date (client-owned)", modify: func(pr *porchv1alpha2.PackageRevision) {
			pr.Spec.Lifecycle = porchv1alpha2.PackageRevisionLifecycleDraft
		}, expected: true},
		{name: "status changed (packageConditions — PR controller owned)", modify: func(pr *porchv1alpha2.PackageRevision) {
			pr.Status.PackageConditions = []porchv1alpha2.PackageCondition{{Type: "new"}}
		}, expected: true},
		{name: "latest-revision label changed", modify: func(pr *porchv1alpha2.PackageRevision) {
			pr.Labels[porchv1alpha2.LatestPackageRevisionKey] = porchv1alpha2.LatestPackageRevisionValue
		}, expected: false},
		{name: "annotations differ - still up to date", modify: func(pr *porchv1alpha2.PackageRevision) {
			pr.Annotations = map[string]string{"foo": "bar"}
		}, expected: true},
		{name: "non-repo-owned label differs - still up to date", modify: func(pr *porchv1alpha2.PackageRevision) {
			pr.Labels["user.example.com/custom"] = "something"
		}, expected: true},
		{name: "ResourcesSizeBytes changed", modify: func(pr *porchv1alpha2.PackageRevision) {
			pr.Status.ResourcesSizeBytes = 12345
		}, expected: false},
		{name: "repository label changed", modify: func(pr *porchv1alpha2.PackageRevision) {
			pr.Labels[RepositoryLabel] = "different-repo"
		}, expected: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			desired := base.DeepCopy()
			if tt.modify != nil {
				tt.modify(desired)
			}
			assert.Equal(t, tt.expected, packageRevisionUpToDate(base, desired))
		})
	}
}

func TestResourcesSizeBytesUpToDate(t *testing.T) {
	tests := []struct {
		name     string
		existing int64
		desired  int64
		expected bool
	}{
		{name: "both zero", existing: 0, desired: 0, expected: true},
		{name: "equal non-zero", existing: 100, desired: 100, expected: true},
		{name: "desired changed", existing: 100, desired: 200, expected: false},
		{name: "desired zero (unknown) - skip comparison", existing: 500, desired: 0, expected: true},
		{name: "existing zero, desired non-zero", existing: 0, desired: 100, expected: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, resourcesSizeBytesUpToDate(tt.existing, tt.desired))
		})
	}
}

// --- Tests: packageRevisionLabels ---

func TestPackageRevisionLabels(t *testing.T) {
	tests := []struct {
		name       string
		isLatest   bool
		wantLatest bool
	}{
		{name: "non-latest", isLatest: false, wantLatest: false},
		{name: "latest", isLatest: true, wantLatest: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pkgRev := &fakePackageRevision{isLatest: tt.isLatest}
			labels := packageRevisionLabels("my-repo", pkgRev)
			assert.Equal(t, "my-repo", labels[RepositoryLabel])
			if tt.wantLatest {
				assert.Equal(t, porchv1alpha2.LatestPackageRevisionValue, labels[porchv1alpha2.LatestPackageRevisionKey])
			} else {
				assert.Equal(t, "false", labels[porchv1alpha2.LatestPackageRevisionKey])
			}
		})
	}
}

func TestPackageRevisionLabelsWithLatest(t *testing.T) {
	t.Run("latest=true", func(t *testing.T) {
		labels := packageRevisionLabelsWithLatest("my-repo", true)
		assert.Equal(t, "my-repo", labels[RepositoryLabel])
		assert.Equal(t, porchv1alpha2.LatestPackageRevisionValue, labels[porchv1alpha2.LatestPackageRevisionKey])
	})

	t.Run("latest=false", func(t *testing.T) {
		labels := packageRevisionLabelsWithLatest("my-repo", false)
		assert.Equal(t, "my-repo", labels[RepositoryLabel])
		assert.Equal(t, "false", labels[porchv1alpha2.LatestPackageRevisionKey])
	})
}

func TestComputeLatestRevisions(t *testing.T) {
	ctx := context.Background()

	t.Run("single package with multiple revisions", func(t *testing.T) {
		v1 := newFakePkgRev("pkg1", "v1", porchv1alpha2.PackageRevisionLifecyclePublished)
		v1.key.Revision = 1
		v2 := newFakePkgRev("pkg1", "v2", porchv1alpha2.PackageRevisionLifecyclePublished)
		v2.key.Revision = 2
		v3 := newFakePkgRev("pkg1", "v3", porchv1alpha2.PackageRevisionLifecyclePublished)
		v3.key.Revision = 3

		result := computeLatestRevisions(ctx, []repository.PackageRevision{v1, v2, v3})
		assert.True(t, result[v3.KubeObjectName()])
		assert.False(t, result[v1.KubeObjectName()])
		assert.False(t, result[v2.KubeObjectName()])
	})

	t.Run("draft packages are excluded", func(t *testing.T) {
		v1 := newFakePkgRev("pkg1", "v1", porchv1alpha2.PackageRevisionLifecyclePublished)
		v1.key.Revision = 1
		draft := newFakePkgRev("pkg1", "ws1", porchv1alpha2.PackageRevisionLifecycleDraft)
		draft.key.Revision = 0

		result := computeLatestRevisions(ctx, []repository.PackageRevision{v1, draft})
		assert.True(t, result[v1.KubeObjectName()])
		assert.False(t, result[draft.KubeObjectName()])
	})

	t.Run("main branch (revision 0) is excluded", func(t *testing.T) {
		main := newFakePkgRev("pkg1", "main", porchv1alpha2.PackageRevisionLifecyclePublished)
		main.key.Revision = 0
		v1 := newFakePkgRev("pkg1", "v1", porchv1alpha2.PackageRevisionLifecyclePublished)
		v1.key.Revision = 1

		result := computeLatestRevisions(ctx, []repository.PackageRevision{main, v1})
		assert.True(t, result[v1.KubeObjectName()])
		assert.False(t, result[main.KubeObjectName()])
	})

	t.Run("multiple packages each get their own latest", func(t *testing.T) {
		pkg1v1 := newFakePkgRev("pkg1", "v1", porchv1alpha2.PackageRevisionLifecyclePublished)
		pkg1v1.key.Revision = 1
		pkg1v2 := newFakePkgRev("pkg1", "v2", porchv1alpha2.PackageRevisionLifecyclePublished)
		pkg1v2.key.Revision = 2
		pkg2v1 := newFakePkgRev("pkg2", "v1", porchv1alpha2.PackageRevisionLifecyclePublished)
		pkg2v1.key.Revision = 1

		result := computeLatestRevisions(ctx, []repository.PackageRevision{pkg1v1, pkg1v2, pkg2v1})
		assert.True(t, result[pkg1v2.KubeObjectName()])
		assert.True(t, result[pkg2v1.KubeObjectName()])
		assert.False(t, result[pkg1v1.KubeObjectName()])
	})

	t.Run("DeletionProposed counts as published", func(t *testing.T) {
		v1 := newFakePkgRev("pkg1", "v1", porchv1alpha2.PackageRevisionLifecyclePublished)
		v1.key.Revision = 1
		v2 := newFakePkgRev("pkg1", "v2", porchv1alpha2.PackageRevisionLifecycleDeletionProposed)
		v2.key.Revision = 2

		result := computeLatestRevisions(ctx, []repository.PackageRevision{v1, v2})
		assert.True(t, result[v2.KubeObjectName()])
		assert.False(t, result[v1.KubeObjectName()])
	})

	t.Run("empty list returns empty map", func(t *testing.T) {
		result := computeLatestRevisions(ctx, nil)
		assert.Empty(t, result)
	})
}

// --- Tests: syncPackageRevisions ---

func TestSyncPackageRevisions(t *testing.T) {
	ctx := context.Background()
	repo := newTestRepo()
	draftPkgRev := newFakePkgRev("pkg1", "ws1", porchv1alpha2.PackageRevisionLifecycleDraft)

	stalePR := porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "stale-pr",
			Namespace: "default",
			Labels:    map[string]string{RepositoryLabel: "my-repo"},
		},
	}

	// A second stale resource, for tests that mix delete outcomes.
	otherStalePR := porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "other-stale-pr",
			Namespace: "default",
			Labels:    map[string]string{RepositoryLabel: "my-repo"},
		},
	}
	pkgRevResource := schema.GroupResource{Group: porchv1alpha2.SchemeGroupVersion.Group, Resource: "packagerevisions"}

	// A published package with source labels, so creating it needs both seed patches.
	seedPkgRev := newFakePkgRev("seed-pkg", "v1", porchv1alpha2.PackageRevisionLifecyclePublished)
	seedPkgRev.key.Revision = 1
	seedPkgRev.meta = metav1.ObjectMeta{Labels: map[string]string{"team": "networking"}}

	// mockCreateWithSeed expects the apply of a new PackageRevision followed by its seed patches.
	mockCreateWithSeed := func(t *testing.T, m *mockclient.MockClient, seedSpecErr error, seedStatus bool) {
		m.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
		sw := mockclient.NewMockSubResourceWriter(t)
		m.EXPECT().Status().Return(sw)
		sw.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
		m.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything, mock.Anything).Return(seedSpecErr).Once()
		if seedStatus {
			sw.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything, mock.Anything).Return(nil).Once()
		}
	}

	unreadablePkgRev := newFakePkgRev("unreadable-pkg", "v1", porchv1alpha2.PackageRevisionLifecyclePublished)
	unreadablePkgRev.key.Revision = 1
	unreadablePkgRev.kptfileErr = errors.New("object not found")

	// Pre-build the "up to date" resource for the skip test
	upToDatePR := buildPackageRevision(ctx, repo, draftPkgRev, false)

	// A user-created PackageRevision (spec.source set) that also exists in git.
	userPkgRev := newFakePkgRev("user-pkg", "ws1", porchv1alpha2.PackageRevisionLifecycleDraft)
	userPR := buildPackageRevision(ctx, repo, userPkgRev, false)
	userPR.Spec.Source = &porchv1alpha2.PackageSource{Init: &porchv1alpha2.PackageInitSpec{}}

	userSource := &porchv1alpha2.PackageSource{Init: &porchv1alpha2.PackageInitSpec{}}
	userCreatedInGitOutdated := porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name:      draftPkgRev.KubeObjectName(),
			Namespace: "default",
			Labels:    map[string]string{RepositoryLabel: "my-repo"},
		},
		Spec: porchv1alpha2.PackageRevisionSpec{Source: userSource},
	}
	userCreatedNotInGit := porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "user-created-pr",
			Namespace: "default",
			Labels:    map[string]string{RepositoryLabel: "my-repo"},
		},
		Spec: porchv1alpha2.PackageRevisionSpec{Source: userSource},
	}

	tests := []struct {
		name           string
		pkgRevs        []repository.PackageRevision
		setupMocks     func(t *testing.T, m *mockclient.MockClient)
		expectError    string
		expectTotal    int
		expectSkipped  int
		expectFailures []string
	}{
		{
			name:        "creates new PackageRevision with seed fields",
			expectTotal: 1,
			pkgRevs:     []repository.PackageRevision{draftPkgRev},
			setupMocks: func(t *testing.T, m *mockclient.MockClient) {
				mockListReturning(m, nil)
				// applyPackageRevision: spec Patch + status Patch (with ForceOwnership)
				m.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
				sw := mockclient.NewMockSubResourceWriter(t)
				sw.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
				// applySeedFields: spec patch may be skipped if specFieldsUpToDate (fake kptfile is empty, no fields to seed).
				// But to match v1alpha1 parity, we SHOULD seed fields. For now, the optimization will skip
				// since desired fields are nil. We don't expect patches if nothing changes.
				// Let the test accept 0 or 2 patches for seed fields depending on what's extracted from Kptfile.
				m.EXPECT().Status().Return(sw)
			},
		},
		{
			name:        "skips up-to-date PackageRevision (including seed fields)",
			expectTotal: 1,
			pkgRevs:     []repository.PackageRevision{draftPkgRev},
			setupMocks: func(t *testing.T, m *mockclient.MockClient) {
				mockListReturning(m, []porchv1alpha2.PackageRevision{*upToDatePR})
				// Even though packageRevisionUpToDate is true, we still call applySeedFields now.
				// The optimization inside applySeedFields will skip patches if fields match.
				// Since upToDatePR has no seed fields, applySeedFields will attempt to patch.
				// But the kptfile extraction will find nil metadata (fake pkgRev has empty kptfile),
				// so specFieldsUpToDate will see desired=nil matching current=nil → skip patch.
				// Same for status: no published data (Draft lifecycle) → skip status patch.
				// Result: No Patch calls expected despite applySeedFields being called.
			},
		},
		{
			name:        "deletes stale PackageRevision",
			expectTotal: 1,
			pkgRevs:     nil,
			setupMocks: func(t *testing.T, m *mockclient.MockClient) {
				mockListReturning(m, []porchv1alpha2.PackageRevision{stalePR})
				m.EXPECT().Delete(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision")).Return(nil)
			},
		},
		{
			name:        "deletes only stale PackageRevisions when mixed with current",
			expectTotal: 2,
			pkgRevs:     []repository.PackageRevision{draftPkgRev},
			setupMocks: func(t *testing.T, m *mockclient.MockClient) {
				// List returns both the current resource (matching draftPkgRev) and a stale one
				mockListReturning(m, []porchv1alpha2.PackageRevision{*upToDatePR, stalePR})
				// Only the stale one should be deleted
				m.EXPECT().Delete(mock.Anything, mock.MatchedBy(func(obj client.Object) bool {
					return obj.GetName() == "stale-pr"
				})).Return(nil)
			},
		},
		{
			name:          "does not update user-created PackageRevision found in git",
			expectSkipped: 1,
			pkgRevs:       []repository.PackageRevision{draftPkgRev},
			setupMocks: func(t *testing.T, m *mockclient.MockClient) {
				mockListReturning(m, []porchv1alpha2.PackageRevision{userCreatedInGitOutdated})
			},
		},
		{
			name:    "does not delete user-created PackageRevision missing from git",
			pkgRevs: nil,
			setupMocks: func(t *testing.T, m *mockclient.MockClient) {
				mockListReturning(m, []porchv1alpha2.PackageRevision{userCreatedNotInGit})
			},
		},
		{
			name:        "deletes stale repo-owned PackageRevision but keeps user-created one",
			expectTotal: 1,
			pkgRevs:     nil,
			setupMocks: func(t *testing.T, m *mockclient.MockClient) {
				mockListReturning(m, []porchv1alpha2.PackageRevision{userCreatedNotInGit, stalePR})
				m.EXPECT().Delete(mock.Anything, mock.MatchedBy(func(obj client.Object) bool {
					return obj.GetName() == "stale-pr"
				})).Return(nil).Once()
			},
		},
		{
			name:          "user-created PackageRevision is skipped and not counted in Total",
			expectTotal:   2,
			expectSkipped: 1,
			pkgRevs:       []repository.PackageRevision{draftPkgRev, userPkgRev},
			setupMocks: func(t *testing.T, m *mockclient.MockClient) {
				mockListReturning(m, []porchv1alpha2.PackageRevision{*upToDatePR, *userPR, stalePR})
				// Only the stale one is deleted; the user-created one is left alone.
				m.EXPECT().Delete(mock.Anything, mock.MatchedBy(func(obj client.Object) bool {
					return obj.GetName() == "stale-pr"
				})).Return(nil).Once()
			},
		},
		{
			name:           "delete error reported as failure but sync continues",
			expectTotal:    1,
			expectFailures: []string{"stale-pr"},
			pkgRevs:        nil,
			setupMocks: func(t *testing.T, m *mockclient.MockClient) {
				mockListReturning(m, []porchv1alpha2.PackageRevision{stalePR})
				m.EXPECT().Delete(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision")).Return(fmt.Errorf("delete failed"))
			},
		},
		{
			// Already deleted by something else after the List, which is the desired state.
			name:        "stale PackageRevision already deleted (NotFound) is not a failure",
			expectTotal: 1,
			pkgRevs:     nil,
			setupMocks: func(t *testing.T, m *mockclient.MockClient) {
				mockListReturning(m, []porchv1alpha2.PackageRevision{stalePR})
				m.EXPECT().Delete(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision")).
					Return(apierrors.NewNotFound(pkgRevResource, "stale-pr")).Once()
			},
		},
		{
			name:           "only non-NotFound delete errors are reported as failures",
			expectTotal:    2,
			expectFailures: []string{"other-stale-pr"},
			pkgRevs:        nil,
			setupMocks: func(t *testing.T, m *mockclient.MockClient) {
				mockListReturning(m, []porchv1alpha2.PackageRevision{stalePR, otherStalePR})
				m.EXPECT().Delete(mock.Anything, mock.MatchedBy(func(obj client.Object) bool {
					return obj.GetName() == "stale-pr"
				})).Return(apierrors.NewNotFound(pkgRevResource, "stale-pr")).Once()
				m.EXPECT().Delete(mock.Anything, mock.MatchedBy(func(obj client.Object) bool {
					return obj.GetName() == "other-stale-pr"
				})).Return(apierrors.NewForbidden(pkgRevResource, "other-stale-pr", fmt.Errorf("denied by webhook"))).Once()
			},
		},
		{
			name:           "seed failure reported as failure but sync continues",
			expectTotal:    1,
			expectFailures: []string{"my-repo.seed-pkg.v1"},
			pkgRevs:        []repository.PackageRevision{seedPkgRev},
			setupMocks: func(t *testing.T, m *mockclient.MockClient) {
				mockListReturning(m, nil)
				mockCreateWithSeed(t, m, fmt.Errorf("webhook denied"), false)
			},
		},
		{
			name:           "unreadable Kptfile reported as failure and nothing is seeded",
			expectTotal:    1,
			expectFailures: []string{"my-repo.unreadable-pkg.v1"},
			pkgRevs:        []repository.PackageRevision{unreadablePkgRev},
			setupMocks: func(t *testing.T, m *mockclient.MockClient) {
				mockListReturning(m, nil)
				mockApplySuccess(t, m)
			},
		},
		{
			name:        "seed conflict (fields owned by the PR controller) is not a failure",
			expectTotal: 1,
			pkgRevs:     []repository.PackageRevision{seedPkgRev},
			setupMocks: func(t *testing.T, m *mockclient.MockClient) {
				mockListReturning(m, nil)
				mockCreateWithSeed(t, m, apierrors.NewConflict(pkgRevResource, "my-repo.seed-pkg.v1", fmt.Errorf("conflict")), true)
			},
		},
		{
			name: "list error",
			setupMocks: func(t *testing.T, m *mockclient.MockClient) {
				m.EXPECT().List(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevisionList"), mock.Anything, mock.Anything).
					Return(fmt.Errorf("list failed"))
			},
			expectError: "list failed",
		},
		{
			name:           "apply error reported as failure but sync continues",
			expectTotal:    1,
			expectFailures: []string{"my-repo.pkg1.ws1"},
			pkgRevs:        []repository.PackageRevision{draftPkgRev},
			setupMocks: func(t *testing.T, m *mockclient.MockClient) {
				mockListReturning(m, nil)
				m.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything, mock.Anything, mock.Anything).
					Return(fmt.Errorf("apply failed"))
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockClient := mockclient.NewMockClient(t)
			tt.setupMocks(t, mockClient)

			r := &RepositoryReconciler{Client: mockClient}
			result, err := r.syncPackageRevisions(ctx, repo, tt.pkgRevs, nil)

			if tt.expectError != "" {
				assert.ErrorContains(t, err, tt.expectError)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.expectTotal, result.Total)
			assert.Equal(t, tt.expectSkipped, result.Skipped)
			var failedNames []string
			for _, f := range result.Failures {
				failedNames = append(failedNames, f.Name)
				assert.Error(t, f.Err)
			}
			assert.Equal(t, tt.expectFailures, failedNames)
		})
	}
}

func TestAddInvalidWorkspaceFailures(t *testing.T) {
	invalid := newFakePkgRev("bad-pkg", "invalid_1", porchv1alpha2.PackageRevisionLifecycleDraft)
	valid := newFakePkgRev("good-pkg", "v1", porchv1alpha2.PackageRevisionLifecycleDraft)

	result := packageRevisionSyncResult{Total: 1}
	// The invalid revision is listed twice, as when it is found in both git and the DB.
	result.addInvalidWorkspaceFailures([]repository.PackageRevision{invalid, valid, invalid})

	assert.Equal(t, 2, result.Total)
	require.Len(t, result.Failures, 1)
	assert.Equal(t, "my-repo.bad-pkg.invalid_1", result.Failures[0].Name)
	assert.ErrorContains(t, result.Failures[0].Err, `invalid workspace name "invalid_1"`)
}

// TestSyncPackageRevisionsReseedsAfterFailedSync covers a seed failure on a package that already
// has status.revision and up-to-date repo-owned fields: only the condition shows it needs seeding.
func TestSyncPackageRevisionsReseedsAfterFailedSync(t *testing.T) {
	ctx := t.Context()

	pkgRev := newFakePkgRev("seeded-pkg", "v1", porchv1alpha2.PackageRevisionLifecyclePublished)
	pkgRev.key.Revision = 1
	pkgRev.meta = metav1.ObjectMeta{Labels: map[string]string{"team": "networking"}}

	tests := []struct {
		name        string
		lastSync    metav1.ConditionStatus
		labelSeeded bool
		seedErr     error
		expectPatch bool
	}{
		{name: "seeds the missing label after a failed sync", lastSync: metav1.ConditionFalse, expectPatch: true},
		{name: "reports the failure again if seeding still fails", lastSync: metav1.ConditionFalse, seedErr: errors.New("webhook denied"), expectPatch: true},
		{name: "does not patch a matching package after a failed sync", lastSync: metav1.ConditionFalse, labelSeeded: true},
		{name: "skips seeded packages after a clean sync", lastSync: metav1.ConditionTrue},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := newTestRepo()
			repo.Status.Conditions = []metav1.Condition{{Type: configapi.RepositoryPackageRevisionsSynced, Status: tt.lastSync}}

			existing := buildPackageRevision(ctx, repo, pkgRev, true)
			existing.TypeMeta = metav1.TypeMeta{} // typed List results have no TypeMeta
			existing.Status.Revision = 1
			if tt.labelSeeded {
				existing.Labels["team"] = "networking"
			}

			mockClient := mockclient.NewMockClient(t)
			mockListReturning(mockClient, []porchv1alpha2.PackageRevision{*existing})
			if tt.expectPatch {
				mockClient.EXPECT().Patch(mock.Anything, mock.MatchedBy(func(pr *porchv1alpha2.PackageRevision) bool {
					return pr.Kind == "PackageRevision" && pr.Labels["team"] == "networking"
				}), mock.Anything, mock.Anything).Return(tt.seedErr).Once()
			}

			r := &RepositoryReconciler{Client: mockClient}
			result, err := r.syncPackageRevisions(ctx, repo, []repository.PackageRevision{pkgRev}, nil)

			require.NoError(t, err)
			if tt.seedErr != nil {
				require.Len(t, result.Failures, 1)
				assert.ErrorIs(t, result.Failures[0].Err, tt.seedErr)
				return
			}
			assert.Empty(t, result.Failures)
		})
	}
}

// --- Tests: applyPackageRevision ---

func TestApplyPackageRevision(t *testing.T) {
	ctx := context.Background()

	pr := &porchv1alpha2.PackageRevision{
		TypeMeta:   metav1.TypeMeta{Kind: "PackageRevision", APIVersion: porchv1alpha2.SchemeGroupVersion.Identifier()},
		ObjectMeta: metav1.ObjectMeta{Name: "test-pr", Namespace: "default"},
		Spec:       porchv1alpha2.PackageRevisionSpec{PackageName: "pkg1"},
		Status:     porchv1alpha2.PackageRevisionStatus{Revision: 1},
	}

	tests := []struct {
		name        string
		setupMocks  func(t *testing.T, m *mockclient.MockClient)
		expectError string
	}{
		{
			name: "success",
			setupMocks: func(t *testing.T, m *mockclient.MockClient) {
				mockApplySuccess(t, m)
			},
		},
		{
			name: "spec patch fails",
			setupMocks: func(t *testing.T, m *mockclient.MockClient) {
				m.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything, mock.Anything, mock.Anything).
					Return(fmt.Errorf("spec patch failed"))
			},
			expectError: "spec patch failed",
		},
		{
			name: "status patch fails",
			setupMocks: func(t *testing.T, m *mockclient.MockClient) {
				m.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything, mock.Anything, mock.Anything).Return(nil)
				sw := mockclient.NewMockSubResourceWriter(t)
				m.EXPECT().Status().Return(sw)
				sw.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything, mock.Anything, mock.Anything).
					Return(fmt.Errorf("status patch failed"))
			},
			expectError: "status patch failed",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockClient := mockclient.NewMockClient(t)
			tt.setupMocks(t, mockClient)

			r := &RepositoryReconciler{Client: mockClient}
			err := r.applyPackageRevision(ctx, pr.DeepCopy())

			if tt.expectError != "" {
				assert.ErrorContains(t, err, tt.expectError)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestBuildPackageRevisionOmitsNonOwnedFields(t *testing.T) {
	ctx := context.Background()
	repo := &configapi.Repository{
		ObjectMeta: metav1.ObjectMeta{Name: "my-repo", Namespace: "default", UID: "repo-uid"},
		Spec:       configapi.RepositorySpec{Deployment: true},
	}

	pkgRev := &fakePackageRevision{}
	pkgRev.key = key.PackageRevisionKey{
		PkgKey:        key.PackageKey{RepoKey: key.RepositoryKey{Namespace: "default", Name: "my-repo"}, Package: "my-pkg"},
		WorkspaceName: "v1",
	}
	pkgRev.kptfile = kptfilev1.KptFile{
		Info: &kptfilev1.PackageInfo{
			ReadinessGates: []kptfilev1.ReadinessGate{{ConditionType: "Ready"}},
		},
		Status: &kptfilev1.Status{
			Conditions: []kptfilev1.Condition{
				{Type: "Ready", Status: kptfilev1.ConditionTrue},
			},
		},
	}

	crd := buildPackageRevision(ctx, repo, pkgRev, false)

	// Verify identity fields are present.
	assert.Equal(t, "my-pkg", crd.Spec.PackageName)
	assert.Equal(t, "my-repo", crd.Spec.RepositoryName)
	assert.Equal(t, "v1", crd.Spec.WorkspaceName)
	assert.True(t, crd.Status.Deployment)

	// Verify Kptfile-derived fields are omitted (PR controller owns them).
	assert.Nil(t, crd.Spec.ReadinessGates)
	assert.Nil(t, crd.Spec.PackageMetadata)
	assert.Nil(t, crd.Status.PackageConditions)
}

// --- Tests: re-sync and race scenarios ---

// TestResyncDoesNotStripNonOwnedStatusFields verifies that when the repo
// controller re-syncs an existing resource (update path), the SSA apply object
// does not include status.revision, status.publishedBy, or status.publishedAt.
// This prevents SSA from removing those fields on re-sync, which was the
// root cause of status.revision being reset to 0 after repo re-sync.
func TestResyncDoesNotStripNonOwnedStatusFields(t *testing.T) {
	ctx := context.Background()
	repo := newTestRepo()

	pkgRev := newFakePkgRev("resync-pkg", "v1", porchv1alpha2.PackageRevisionLifecyclePublished)
	pkgRev.key.Revision = 1
	pkgRev.commitTime = time.Date(2025, 6, 15, 10, 30, 0, 0, time.UTC)
	pkgRev.commitAuthor = "user@example.com"

	// Build the resource as the repo controller would for the update path.
	crd := buildPackageRevision(ctx, repo, pkgRev, true)

	// Lifecycle is determined from git state by repo controller
	assert.Equal(t, porchv1alpha2.PackageRevisionLifecyclePublished, crd.Spec.Lifecycle, "spec.lifecycle set by repo controller from git state")
	// The resource must NOT contain publish metadata — those are PR-controller-owned and set via applySeedFields.
	assert.Equal(t, 0, crd.Status.Revision, "status.revision must not be set by repo controller")
	assert.Empty(t, crd.Status.PublishedBy, "status.publishedBy must not be set by repo controller")
	assert.Nil(t, crd.Status.PublishedAt, "status.publishedAt must not be set by repo controller")
}

// TestSyncUpdatePathSkipsSeedFields verifies that applySeedFields
// is NOT called on the update path (matches v1alpha1 behavior).
func TestSyncUpdatePathSkipsSeedFields(t *testing.T) {
	ctx := context.Background()
	repo := newTestRepo()

	pkgRev := newFakePkgRev("existing-pkg", "v1", porchv1alpha2.PackageRevisionLifecyclePublished)
	pkgRev.selfLock = kptfilev1.Locator{
		Type: kptfilev1.GitOrigin,
		Git:  &kptfilev1.GitLock{Repo: "https://example.com/repo.git", Ref: "main", Directory: "existing-pkg", Commit: "new-commit"},
	}

	// Existing resource - update should NOT trigger applySeedFields
	existingPR := buildPackageRevision(ctx, repo, pkgRev, true)
	existingPR.Status.SelfLock = nil // different from desired → triggers update

	mockClient := mockclient.NewMockClient(t)
	mockListReturning(mockClient, []porchv1alpha2.PackageRevision{*existingPR})

	// Only applyPackageRevision calls expected (1 spec Patch + 1 status Patch).
	// No applySeedFields on update path.
	mockClient.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()
	sw := mockclient.NewMockSubResourceWriter(t)
	mockClient.EXPECT().Status().Return(sw).Once()
	sw.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()

	r := &RepositoryReconciler{Client: mockClient}
	result, err := r.syncPackageRevisions(ctx, repo, []repository.PackageRevision{pkgRev}, nil)
	assert.NoError(t, err)
	assert.Empty(t, result.Failures)
}

// --- Tests: sourceMetadata ---

func TestSourceMetadata(t *testing.T) {
	t.Run("empty meta returns nil", func(t *testing.T) {
		pkgRev := &fakePackageRevision{}
		labels, annotations := sourceMetadata(pkgRev)
		assert.Nil(t, labels)
		assert.Nil(t, annotations)
	})

	t.Run("system labels are excluded", func(t *testing.T) {
		pkgRev := &fakePackageRevision{
			meta: metav1.ObjectMeta{
				Labels: map[string]string{
					porchv1alpha2.RepositoryLabelKey:       "my-repo",
					porchv1alpha2.LatestPackageRevisionKey: "true",
					"kpt.dev/latest-revision":              "true", // v1alpha1 variant
					"app.kubernetes.io/name":               "my-app",
				},
			},
		}
		labels, annotations := sourceMetadata(pkgRev)
		assert.Equal(t, map[string]string{"app.kubernetes.io/name": "my-app"}, labels)
		assert.Nil(t, annotations)
	})

	t.Run("only system labels returns nil", func(t *testing.T) {
		pkgRev := &fakePackageRevision{
			meta: metav1.ObjectMeta{
				Labels: map[string]string{
					porchv1alpha2.RepositoryLabelKey:       "my-repo",
					porchv1alpha2.LatestPackageRevisionKey: "true",
					"kpt.dev/latest-revision":              "true",
				},
			},
		}
		labels, annotations := sourceMetadata(pkgRev)
		assert.Nil(t, labels)
		assert.Nil(t, annotations)
	})

	t.Run("annotations are passed through", func(t *testing.T) {
		pkgRev := &fakePackageRevision{
			meta: metav1.ObjectMeta{
				Annotations: map[string]string{
					"team":    "platform",
					"purpose": "infra",
				},
			},
		}
		labels, annotations := sourceMetadata(pkgRev)
		assert.Nil(t, labels)
		assert.Equal(t, map[string]string{"team": "platform", "purpose": "infra"}, annotations)
	})

	t.Run("mixed labels and annotations", func(t *testing.T) {
		pkgRev := &fakePackageRevision{
			meta: metav1.ObjectMeta{
				Labels: map[string]string{
					porchv1alpha2.RepositoryLabelKey: "repo",
					"env":                            "production",
					"app":                            "frontend",
				},
				Annotations: map[string]string{
					"description": "production frontend",
				},
			},
		}
		labels, annotations := sourceMetadata(pkgRev)
		assert.Equal(t, map[string]string{"env": "production", "app": "frontend"}, labels)
		assert.Equal(t, map[string]string{"description": "production frontend"}, annotations)
	})
}

// --- Tests: applySeedFields with source metadata ---

func TestApplySeedFieldsWithSourceMetadata(t *testing.T) {
	ctx := context.Background()
	repo := newTestRepo()

	t.Run("source labels included in seed spec apply", func(t *testing.T) {
		pkgRev := newFakePkgRev("labeled-pkg", "v1", porchv1alpha2.PackageRevisionLifecyclePublished)
		pkgRev.key.Revision = 1
		pkgRev.meta = metav1.ObjectMeta{
			Labels: map[string]string{
				porchv1alpha2.RepositoryLabelKey: "my-repo",    // system — should be excluded
				"team":                           "networking", // source — should be included
				"env":                            "staging",    // source — should be included
			},
			Annotations: map[string]string{
				"contact": "team-net@example.com",
			},
		}

		// Build the CRD first (as applyDesiredPackageRevisions would)
		crd := buildPackageRevision(ctx, repo, pkgRev, true)

		mockClient := mockclient.NewMockClient(t)

		// Expect seed spec Patch with source labels in ObjectMeta
		var seedSpecObj *porchv1alpha2.PackageRevision
		mockClient.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything, mock.Anything).
			Run(func(_ context.Context, obj client.Object, _ client.Patch, _ ...client.PatchOption) {
				seedSpecObj = obj.(*porchv1alpha2.PackageRevision)
			}).Return(nil).Once()

		// Expect seed status Patch
		sw := mockclient.NewMockSubResourceWriter(t)
		mockClient.EXPECT().Status().Return(sw)
		sw.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything, mock.Anything).Return(nil).Once()

		r := &RepositoryReconciler{Client: mockClient}
		require.NoError(t, r.applySeedFields(ctx, pkgRev, crd, metav1.ObjectMeta{}))

		// Verify source labels (excluding system) are in the seed apply ObjectMeta
		require.NotNil(t, seedSpecObj)
		assert.Equal(t, "networking", seedSpecObj.Labels["team"])
		assert.Equal(t, "staging", seedSpecObj.Labels["env"])
		assert.NotContains(t, seedSpecObj.Labels, porchv1alpha2.RepositoryLabelKey)

		// Verify annotations are included
		assert.Equal(t, "team-net@example.com", seedSpecObj.Annotations["contact"])
	})

	t.Run("no source metadata means no labels on seed ObjectMeta", func(t *testing.T) {
		pkgRev := newFakePkgRev("bare-pkg", "v1", porchv1alpha2.PackageRevisionLifecycleDraft)
		// meta left empty — no source labels/annotations
		// kptfile also empty — no extracted metadata

		crd := buildPackageRevision(ctx, repo, pkgRev, false)

		mockClient := mockclient.NewMockClient(t)

		// With the patch-skipping optimization: since kptfile is empty, extraction yields nil metadata.
		// specFieldsUpToDate will see: desired=(nil gates, nil metadata, nil labels) all matching current.
		// statusFieldsUpToDate will see: desired=(nil conditions) matching current (Draft, no published data).
		// Result: No patches expected because fields are already up-to-date.

		r := &RepositoryReconciler{Client: mockClient}
		require.NoError(t, r.applySeedFields(ctx, pkgRev, crd, metav1.ObjectMeta{}))

		// No patches should occur with the optimization. Test passes if no mock violations.
	})
}

// TestApplySeedFieldsErrors verifies that seed patch failures, except Conflicts, are returned.
func TestApplySeedFieldsErrors(t *testing.T) {
	ctx := context.Background()
	repo := newTestRepo()
	gr := schema.GroupResource{Group: porchv1alpha2.SchemeGroupVersion.Group, Resource: "packagerevisions"}
	conflict := apierrors.NewConflict(gr, "my-repo.seed-pkg.v1", fmt.Errorf("field owned by another manager"))

	// A published package with source labels needs both a spec and a status seed patch.
	newSeedPkgRev := func() *fakePackageRevision {
		pkgRev := newFakePkgRev("seed-pkg", "v1", porchv1alpha2.PackageRevisionLifecyclePublished)
		pkgRev.key.Revision = 1
		pkgRev.meta = metav1.ObjectMeta{Labels: map[string]string{"team": "networking"}}
		return pkgRev
	}

	tests := []struct {
		name        string
		specErr     error
		statusErr   error
		expectPatch bool // whether the status seed patch is expected
		expectError string
	}{
		{name: "both seed patches succeed", expectPatch: true},
		{name: "spec seed failure is returned and the status is not seeded", specErr: fmt.Errorf("webhook denied"), expectError: "failed to seed spec: webhook denied"},
		{name: "spec seed conflict is ignored", specErr: conflict, expectPatch: true},
		{name: "status seed failure is returned", statusErr: fmt.Errorf("quota exceeded"), expectPatch: true, expectError: "failed to seed status: quota exceeded"},
		{name: "status seed conflict is ignored", statusErr: conflict, expectPatch: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pkgRev := newSeedPkgRev()
			crd := buildPackageRevision(ctx, repo, pkgRev, true)

			mockClient := mockclient.NewMockClient(t)
			// Seed patches use a single option (the seed field manager), no ForceOwnership.
			mockClient.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything, mock.Anything).
				Return(tt.specErr).Once()
			if tt.expectPatch {
				sw := mockclient.NewMockSubResourceWriter(t)
				mockClient.EXPECT().Status().Return(sw).Once()
				sw.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything, mock.Anything).
					Return(tt.statusErr).Once()
			}

			r := &RepositoryReconciler{Client: mockClient}
			err := r.applySeedFields(ctx, pkgRev, crd, metav1.ObjectMeta{})

			if tt.expectError != "" {
				assert.EqualError(t, err, tt.expectError)
				return
			}
			assert.NoError(t, err)
		})
	}
}

// --- Tests: Optimization Functions (specFieldsUpToDate, statusFieldsUpToDate, filterSystemLabels) ---

// TestFilterSystemLabels tests filtering system-managed labels from source labels.
func TestFilterSystemLabels(t *testing.T) {
	tests := []struct {
		name     string
		input    map[string]string
		expected map[string]string
	}{
		{
			name:     "empty map returns nil",
			input:    map[string]string{},
			expected: nil,
		},
		{
			name: "only system labels returns nil",
			input: map[string]string{
				porchv1alpha2.RepositoryLabelKey:       "my-repo",
				porchv1alpha2.LatestPackageRevisionKey: "true",
				"kpt.dev/latest-revision":              "true",
			},
			expected: nil,
		},
		{
			name: "only user labels returns all",
			input: map[string]string{
				"env":  "prod",
				"team": "platform",
			},
			expected: map[string]string{
				"env":  "prod",
				"team": "platform",
			},
		},
		{
			name: "mixed labels filters system only",
			input: map[string]string{
				porchv1alpha2.RepositoryLabelKey:       "my-repo",
				"env":                                  "prod",
				porchv1alpha2.LatestPackageRevisionKey: "true",
				"team":                                 "platform",
				"kpt.dev/latest-revision":              "true",
			},
			expected: map[string]string{
				"env":  "prod",
				"team": "platform",
			},
		},
		{
			name:     "nil input returns nil",
			input:    nil,
			expected: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := filterSystemLabels(tt.input)
			assert.Equal(t, tt.expected, result)
		})
	}
}

// TestSpecFieldsUpToDate tests the optimization check for spec seed fields.
func TestSpecFieldsUpToDate(t *testing.T) {
	tests := []struct {
		name                     string
		crd                      *porchv1alpha2.PackageRevision
		desiredGates             []porchv1alpha2.ReadinessGate
		desiredMeta              *porchv1alpha2.PackageMetadata
		desiredSourceLabels      map[string]string
		desiredSourceAnnotations map[string]string
		expectedUpToDate         bool
	}{
		{
			name: "all fields match returns true",
			crd: &porchv1alpha2.PackageRevision{
				Spec: porchv1alpha2.PackageRevisionSpec{
					ReadinessGates: []porchv1alpha2.ReadinessGate{
						{ConditionType: "Ready"},
					},
					PackageMetadata: &porchv1alpha2.PackageMetadata{
						Labels:      map[string]string{"env": "prod"},
						Annotations: map[string]string{"team": "platform"},
					},
				},
				ObjectMeta: metav1.ObjectMeta{
					// Object labels must include both the source label ("env") and the
					// promoted packageMetadata label ("porch.kpt.dev/kptfile-label__env")
					// for the object to be considered fully up-to-date.
					Labels: map[string]string{
						"env":                              "prod",
						"porch.kpt.dev/kptfile-label__env": "prod",
					},
					Annotations: map[string]string{"team": "platform"},
				},
			},
			desiredGates: []porchv1alpha2.ReadinessGate{
				{ConditionType: "Ready"},
			},
			desiredMeta: &porchv1alpha2.PackageMetadata{
				Labels:      map[string]string{"env": "prod"},
				Annotations: map[string]string{"team": "platform"},
			},
			desiredSourceLabels:      map[string]string{"env": "prod"},
			desiredSourceAnnotations: map[string]string{"team": "platform"},
			expectedUpToDate:         true,
		},
		{
			name: "different ReadinessGates returns false",
			crd: &porchv1alpha2.PackageRevision{
				Spec: porchv1alpha2.PackageRevisionSpec{
					ReadinessGates: []porchv1alpha2.ReadinessGate{
						{ConditionType: "Ready"},
					},
				},
			},
			desiredGates: []porchv1alpha2.ReadinessGate{
				{ConditionType: "Rendered"},
			},
			expectedUpToDate: false,
		},
		{
			name: "different PackageMetadata returns false",
			crd: &porchv1alpha2.PackageRevision{
				Spec: porchv1alpha2.PackageRevisionSpec{
					PackageMetadata: &porchv1alpha2.PackageMetadata{
						Labels: map[string]string{"env": "prod"},
					},
				},
			},
			desiredMeta: &porchv1alpha2.PackageMetadata{
				Labels: map[string]string{"env": "dev"},
			},
			expectedUpToDate: false,
		},
		{
			name: "different source labels returns false",
			crd: &porchv1alpha2.PackageRevision{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						"env":                                  "prod",
						porchv1alpha2.RepositoryLabelKey:       "my-repo",
						porchv1alpha2.LatestPackageRevisionKey: "true",
					},
				},
			},
			desiredSourceLabels: map[string]string{"env": "dev"},
			expectedUpToDate:    false,
		},
		{
			name: "different source annotations returns false",
			crd: &porchv1alpha2.PackageRevision{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{"team": "platform"},
				},
			},
			desiredSourceAnnotations: map[string]string{"team": "infrastructure"},
			expectedUpToDate:         false,
		},
		{
			name: "all nil/empty fields returns true",
			crd: &porchv1alpha2.PackageRevision{
				Spec: porchv1alpha2.PackageRevisionSpec{
					ReadinessGates:  nil,
					PackageMetadata: nil,
				},
				ObjectMeta: metav1.ObjectMeta{},
			},
			desiredGates:             nil,
			desiredMeta:              nil,
			desiredSourceLabels:      nil,
			desiredSourceAnnotations: nil,
			expectedUpToDate:         true,
		},
		{
			name: "system labels in CRD are filtered out for comparison",
			crd: &porchv1alpha2.PackageRevision{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						"env":                                  "prod",
						porchv1alpha2.RepositoryLabelKey:       "my-repo",
						porchv1alpha2.LatestPackageRevisionKey: "true",
						"team":                                 "platform",
					},
				},
			},
			desiredSourceLabels: map[string]string{
				"env":  "prod",
				"team": "platform",
			},
			expectedUpToDate: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := specFieldsUpToDate(tt.crd, tt.desiredGates, tt.desiredMeta, tt.desiredSourceLabels, tt.desiredSourceAnnotations)
			assert.Equal(t, tt.expectedUpToDate, result, "specFieldsUpToDate result mismatch")
		})
	}
}

// TestStatusFieldsUpToDate tests the optimization check for status seed fields.
func TestStatusFieldsUpToDate(t *testing.T) {
	pastTime := metav1.Time{Time: time.Now().Add(-1 * time.Hour)}
	futureTime := metav1.Time{Time: time.Now().Add(1 * time.Hour)}

	tests := []struct {
		name               string
		crd                *porchv1alpha2.PackageRevision
		desiredConditions  []porchv1alpha2.PackageCondition
		desiredRevision    int
		desiredPublishedBy string
		desiredPublishedAt *metav1.Time
		expectedUpToDate   bool
	}{
		{
			name: "all fields match returns true",
			crd: &porchv1alpha2.PackageRevision{
				Status: porchv1alpha2.PackageRevisionStatus{
					PackageConditions: []porchv1alpha2.PackageCondition{
						{Type: "Ready", Status: porchv1alpha2.PackageConditionTrue},
					},
					Revision:    5,
					PublishedBy: "user@example.com",
					PublishedAt: &pastTime,
				},
			},
			desiredConditions: []porchv1alpha2.PackageCondition{
				{Type: "Ready", Status: porchv1alpha2.PackageConditionTrue},
			},
			desiredRevision:    5,
			desiredPublishedBy: "user@example.com",
			desiredPublishedAt: &pastTime,
			expectedUpToDate:   true,
		},
		{
			name: "different PackageConditions returns false",
			crd: &porchv1alpha2.PackageRevision{
				Status: porchv1alpha2.PackageRevisionStatus{
					PackageConditions: []porchv1alpha2.PackageCondition{
						{Type: "Ready", Status: porchv1alpha2.PackageConditionTrue},
					},
				},
			},
			desiredConditions: []porchv1alpha2.PackageCondition{
				{Type: "Ready", Status: porchv1alpha2.PackageConditionFalse},
			},
			expectedUpToDate: false,
		},
		{
			name: "different Revision returns false",
			crd: &porchv1alpha2.PackageRevision{
				Status: porchv1alpha2.PackageRevisionStatus{
					Revision: 5,
				},
			},
			desiredRevision:  6,
			expectedUpToDate: false,
		},
		{
			name: "different PublishedBy returns false",
			crd: &porchv1alpha2.PackageRevision{
				Status: porchv1alpha2.PackageRevisionStatus{
					PublishedBy: "user@example.com",
				},
			},
			desiredPublishedBy: "other@example.com",
			expectedUpToDate:   false,
		},
		{
			name: "different PublishedAt times returns false",
			crd: &porchv1alpha2.PackageRevision{
				Status: porchv1alpha2.PackageRevisionStatus{
					PublishedAt: &pastTime,
				},
			},
			desiredPublishedAt: &futureTime,
			expectedUpToDate:   false,
		},
		{
			name: "all nil/zero fields returns true",
			crd: &porchv1alpha2.PackageRevision{
				Status: porchv1alpha2.PackageRevisionStatus{
					PackageConditions: nil,
					Revision:          0,
					PublishedBy:       "",
					PublishedAt:       nil,
				},
			},
			desiredConditions:  nil,
			desiredRevision:    0,
			desiredPublishedBy: "",
			desiredPublishedAt: nil,
			expectedUpToDate:   true,
		},
		{
			name: "both PublishedAt nil returns true",
			crd: &porchv1alpha2.PackageRevision{
				Status: porchv1alpha2.PackageRevisionStatus{
					PublishedAt: nil,
				},
			},
			desiredPublishedAt: nil,
			expectedUpToDate:   true,
		},
		{
			name: "one PublishedAt nil returns false",
			crd: &porchv1alpha2.PackageRevision{
				Status: porchv1alpha2.PackageRevisionStatus{
					PublishedAt: &pastTime,
				},
			},
			desiredPublishedAt: nil,
			expectedUpToDate:   false,
		},
		{
			name: "empty conditions list matches nil",
			crd: &porchv1alpha2.PackageRevision{
				Status: porchv1alpha2.PackageRevisionStatus{
					PackageConditions: []porchv1alpha2.PackageCondition{},
				},
			},
			desiredConditions: nil,
			expectedUpToDate:  true, // equality.Semantic.DeepEqual treats empty and nil as equal
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := statusFieldsUpToDate(tt.crd, tt.desiredConditions, tt.desiredRevision, tt.desiredPublishedBy, tt.desiredPublishedAt)
			assert.Equal(t, tt.expectedUpToDate, result, "statusFieldsUpToDate result mismatch")
		})
	}
}

// TestTimesEqual tests the TimesEqual utility function.
func TestTimesEqual(t *testing.T) {
	time1 := metav1.NewTime(time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC))
	time2 := metav1.NewTime(time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)) // same as time1
	time3 := metav1.NewTime(time.Date(2025, 1, 2, 12, 0, 0, 0, time.UTC)) // different

	tests := []struct {
		name     string
		a        *metav1.Time
		b        *metav1.Time
		expected bool
	}{
		{
			name:     "both nil returns true",
			a:        nil,
			b:        nil,
			expected: true,
		},
		{
			name:     "one nil returns false",
			a:        &time1,
			b:        nil,
			expected: false,
		},
		{
			name:     "other nil returns false",
			a:        nil,
			b:        &time1,
			expected: false,
		},
		{
			name:     "identical times returns true",
			a:        &time1,
			b:        &time2,
			expected: true,
		},
		{
			name:     "different times returns false",
			a:        &time1,
			b:        &time3,
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := porchv1alpha2.TimesEqual(tt.a, tt.b)
			assert.Equal(t, tt.expected, result, "TimesEqual result mismatch")
		})
	}
}

// --- Tests: isMigrating ---

func TestIsMigrating(t *testing.T) {
	t.Run("returns false for nil repo", func(t *testing.T) {
		assert.False(t, isMigrating(nil))
	})

	t.Run("returns false when annotations nil", func(t *testing.T) {
		repo := &configapi.Repository{}
		assert.False(t, isMigrating(repo))
	})

	t.Run("returns false when migration annotation not set", func(t *testing.T) {
		repo := &configapi.Repository{
			ObjectMeta: metav1.ObjectMeta{
				Annotations: map[string]string{
					"other": "value",
				},
			},
		}
		assert.False(t, isMigrating(repo))
	})

	t.Run("returns true when migration annotation enabled", func(t *testing.T) {
		repo := &configapi.Repository{
			ObjectMeta: metav1.ObjectMeta{
				Annotations: map[string]string{
					configapi.AnnotationKeyV1Alpha2Migration: configapi.AnnotationValueMigrationEnabled,
				},
			},
		}
		assert.True(t, isMigrating(repo))
	})
}

// --- Tests: mergeMetadata ---

func TestMergeMetadata(t *testing.T) {
	t.Run("both nil returns nil", func(t *testing.T) {
		result := mergeMetadata(nil, nil)
		assert.Nil(t, result)
	})

	t.Run("only git metadata", func(t *testing.T) {
		git := map[string]string{"key1": "val1"}
		result := mergeMetadata(git, nil)
		assert.Equal(t, map[string]string{"key1": "val1"}, result)
	})

	t.Run("only v1 metadata", func(t *testing.T) {
		v1 := map[string]string{"key2": "val2"}
		result := mergeMetadata(nil, v1)
		assert.Equal(t, map[string]string{"key2": "val2"}, result)
	})

	t.Run("git takes precedence over v1", func(t *testing.T) {
		git := map[string]string{"common": "from-git"}
		v1 := map[string]string{"common": "from-v1", "v1-only": "val"}
		result := mergeMetadata(git, v1)
		assert.Equal(t, map[string]string{"common": "from-git", "v1-only": "val"}, result)
	})

	t.Run("combines non-overlapping keys", func(t *testing.T) {
		git := map[string]string{"git": "yes"}
		v1 := map[string]string{"v1": "yes"}
		result := mergeMetadata(git, v1)
		assert.Equal(t, map[string]string{"git": "yes", "v1": "yes"}, result)
	})
}

// --- Tests: v1alpha1 metadata carry-over ---

// TestApplySeedFieldsCarriesV1Alpha1Metadata checks v1alpha1 user metadata reaches the seed spec apply, with
// git metadata winning on conflicts.
func TestApplySeedFieldsCarriesV1Alpha1Metadata(t *testing.T) {
	ctx := context.Background()
	repo := newTestRepo()
	pkgRev := newFakePkgRev("migrated-pkg", "v1", porchv1alpha2.PackageRevisionLifecyclePublished)
	pkgRev.key.Revision = 1
	pkgRev.meta = metav1.ObjectMeta{Labels: map[string]string{"shared": "git-value"}}
	crd := buildPackageRevision(ctx, repo, pkgRev, true)

	mockClient := mockclient.NewMockClient(t)
	var seedSpecObj *porchv1alpha2.PackageRevision
	mockClient.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything, mock.Anything).
		Run(func(_ context.Context, obj client.Object, _ client.Patch, _ ...client.PatchOption) {
			seedSpecObj = obj.(*porchv1alpha2.PackageRevision)
		}).Return(nil).Once()
	sw := mockclient.NewMockSubResourceWriter(t)
	mockClient.EXPECT().Status().Return(sw)
	sw.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything, mock.Anything).Return(nil).Once()

	r := &RepositoryReconciler{Client: mockClient}
	require.NoError(t, r.applySeedFields(ctx, pkgRev, crd, metav1.ObjectMeta{
		Labels:      map[string]string{"team": "networking", "shared": "v1-value", porchv1alpha2.RepositoryLabelKey: "x"},
		Annotations: map[string]string{"contact": "team-net@example.com", "porch.kpt.dev/render-request": "1"},
	}))

	require.NotNil(t, seedSpecObj)
	assert.Equal(t, "networking", seedSpecObj.Labels["team"])
	assert.Equal(t, "git-value", seedSpecObj.Labels["shared"])
	assert.NotEqual(t, "x", seedSpecObj.Labels[porchv1alpha2.RepositoryLabelKey])
	assert.Equal(t, map[string]string{"contact": "team-net@example.com"}, seedSpecObj.Annotations)
}

func TestKeepPublishedLifecycle(t *testing.T) {
	tests := []struct {
		name     string
		existing porchv1alpha2.PackageRevisionLifecycle
		desired  porchv1alpha2.PackageRevisionLifecycle
		want     porchv1alpha2.PackageRevisionLifecycle
	}{
		{"deletion proposed is kept over published", porchv1alpha2.PackageRevisionLifecycleDeletionProposed, porchv1alpha2.PackageRevisionLifecyclePublished, porchv1alpha2.PackageRevisionLifecycleDeletionProposed},
		{"published is kept over deletion proposed", porchv1alpha2.PackageRevisionLifecyclePublished, porchv1alpha2.PackageRevisionLifecycleDeletionProposed, porchv1alpha2.PackageRevisionLifecyclePublished},
		{"published stays published", porchv1alpha2.PackageRevisionLifecyclePublished, porchv1alpha2.PackageRevisionLifecyclePublished, porchv1alpha2.PackageRevisionLifecyclePublished},
		{"draft takes the git lifecycle", porchv1alpha2.PackageRevisionLifecycleDraft, porchv1alpha2.PackageRevisionLifecyclePublished, porchv1alpha2.PackageRevisionLifecyclePublished},
		{"proposed takes the git lifecycle", porchv1alpha2.PackageRevisionLifecycleProposed, porchv1alpha2.PackageRevisionLifecycleDraft, porchv1alpha2.PackageRevisionLifecycleDraft},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			existing := &porchv1alpha2.PackageRevision{Spec: porchv1alpha2.PackageRevisionSpec{Lifecycle: tt.existing}}
			desired := &porchv1alpha2.PackageRevision{Spec: porchv1alpha2.PackageRevisionSpec{Lifecycle: tt.desired}}
			keepPublishedLifecycle(existing, desired)
			assert.Equal(t, tt.want, desired.Spec.Lifecycle)
		})
	}
}

// TestSyncUpdateKeepsDeletionProposed verifies the update path does not replace a
// DeletionProposed lifecycle with the Published lifecycle derived from git.
func TestSyncUpdateKeepsDeletionProposed(t *testing.T) {
	ctx := context.Background()
	repo := newTestRepo()

	pkgRev := newFakePkgRev("existing-pkg", "v1", porchv1alpha2.PackageRevisionLifecyclePublished)
	pkgRev.selfLock = kptfilev1.Locator{
		Type: kptfilev1.GitOrigin,
		Git:  &kptfilev1.GitLock{Repo: "https://example.com/repo.git", Ref: "main", Directory: "existing-pkg", Commit: "new-commit"},
	}

	// The existing resource differs from git in selfLock, so the sync applies it.
	existingPR := buildPackageRevision(ctx, repo, pkgRev, true)
	existingPR.Spec.Lifecycle = porchv1alpha2.PackageRevisionLifecycleDeletionProposed
	existingPR.Status.SelfLock = nil

	mockClient := mockclient.NewMockClient(t)
	mockListReturning(mockClient, []porchv1alpha2.PackageRevision{*existingPR})

	var specPatchObj *porchv1alpha2.PackageRevision
	mockClient.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything, mock.Anything, mock.Anything).
		Run(func(_ context.Context, obj client.Object, _ client.Patch, _ ...client.PatchOption) {
			specPatchObj = obj.(*porchv1alpha2.PackageRevision)
		}).Return(nil).Once()
	sw := mockclient.NewMockSubResourceWriter(t)
	mockClient.EXPECT().Status().Return(sw).Once()
	sw.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything, mock.Anything, mock.Anything).Return(nil).Once()

	r := &RepositoryReconciler{Client: mockClient}
	result, err := r.syncPackageRevisions(ctx, repo, []repository.PackageRevision{pkgRev}, nil)
	require.NoError(t, err)
	assert.Empty(t, result.Failures)

	require.NotNil(t, specPatchObj)
	assert.Equal(t, porchv1alpha2.PackageRevisionLifecycleDeletionProposed, specPatchObj.Spec.Lifecycle)
}
