package packagerevision

import (
	"testing"

	kptfilev1 "github.com/kptdev/kpt/api/kptfile/v1"
	"github.com/kptdev/porch/api/porch/key"
	porchv1alpha2 "github.com/kptdev/porch/api/porch/v1alpha2"
	configapi "github.com/kptdev/porch/api/porchconfig/v1alpha1"
	mockrepository "github.com/kptdev/porch/test/mockery/mocks/porch/pkg/repository"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestGetCloneFromSourceClone(t *testing.T) {
	r := &PackageRevisionReconciler{}
	pr := &porchv1alpha2.PackageRevision{
		Spec: porchv1alpha2.PackageRevisionSpec{
			Source: &porchv1alpha2.PackageSource{
				CloneFrom: &porchv1alpha2.UpstreamPackage{
					UpstreamRef: &porchv1alpha2.PackageRevisionRef{Name: "source.pkg.v1"},
				},
			},
		},
	}

	result := r.getCloneFrom(pr)
	assert.Equal(t, "source.pkg.v1", result.UpstreamRef.Name)
}

func TestGetCloneFromSubpackageClone(t *testing.T) {
	r := &PackageRevisionReconciler{}
	pr := &porchv1alpha2.PackageRevision{
		Spec: porchv1alpha2.PackageRevisionSpec{
			Source: &porchv1alpha2.PackageSource{
				CloneFrom: &porchv1alpha2.UpstreamPackage{
					UpstreamRef: &porchv1alpha2.PackageRevisionRef{Name: "source.pkg.v1"},
				},
			},
			SubpackageOperation: &porchv1alpha2.SubpackageOperation{
				SubpackageDir: "my-subpkg",
				CloneFrom: &porchv1alpha2.UpstreamPackage{
					UpstreamRef: &porchv1alpha2.PackageRevisionRef{Name: "subpkg-upstream.pkg.v1"},
				},
			},
		},
	}

	result := r.getCloneFrom(pr)
	assert.Equal(t, "subpkg-upstream.pkg.v1", result.UpstreamRef.Name)
}

func TestGetCloneFromSubpackageCloneWithoutCreationSource(t *testing.T) {
	// SubpackageOperation.CloneFrom takes precedence regardless of CreationSource.
	r := &PackageRevisionReconciler{}
	pr := &porchv1alpha2.PackageRevision{
		Spec: porchv1alpha2.PackageRevisionSpec{
			Source: &porchv1alpha2.PackageSource{
				CloneFrom: &porchv1alpha2.UpstreamPackage{
					UpstreamRef: &porchv1alpha2.PackageRevisionRef{Name: "source.pkg.v1"},
				},
			},
			SubpackageOperation: &porchv1alpha2.SubpackageOperation{
				SubpackageDir: "my-subpkg",
				CloneFrom: &porchv1alpha2.UpstreamPackage{
					UpstreamRef: &porchv1alpha2.PackageRevisionRef{Name: "subpkg-upstream.pkg.v1"},
				},
			},
		},
	}

	result := r.getCloneFrom(pr)
	assert.Equal(t, "subpkg-upstream.pkg.v1", result.UpstreamRef.Name)
}

func TestGetClonePackagenameSource(t *testing.T) {
	r := &PackageRevisionReconciler{}
	pr := &porchv1alpha2.PackageRevision{
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName: "my-pkg",
		},
	}

	assert.Equal(t, "my-pkg", r.getClonePackagename(pr))
}

func TestGetClonePackagenameSubpackage(t *testing.T) {
	// Uses dot-separated full path (ComposeSubpkgObjName), not just the base name.
	r := &PackageRevisionReconciler{}
	pr := &porchv1alpha2.PackageRevision{
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName: "my-pkg",
			SubpackageOperation: &porchv1alpha2.SubpackageOperation{
				SubpackageDir: "level1/level2/my-subpkg",
				CloneFrom: &porchv1alpha2.UpstreamPackage{
					UpstreamRef: &porchv1alpha2.PackageRevisionRef{Name: "upstream.pkg.v1"},
				},
			},
		},
	}

	assert.Equal(t, "level1.level2.my-subpkg", r.getClonePackagename(pr))
}

func TestGetClonePackagenameSubpackageWithoutCreationSource(t *testing.T) {
	// CreationSource is no longer required — subpackage name is used regardless.
	r := &PackageRevisionReconciler{}
	pr := &porchv1alpha2.PackageRevision{
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName: "my-pkg",
			SubpackageOperation: &porchv1alpha2.SubpackageOperation{
				SubpackageDir: "level1/my-subpkg",
				CloneFrom: &porchv1alpha2.UpstreamPackage{
					UpstreamRef: &porchv1alpha2.PackageRevisionRef{Name: "upstream.pkg.v1"},
				},
			},
		},
	}

	assert.Equal(t, "level1.my-subpkg", r.getClonePackagename(pr))
}

func TestCloneFromUpstreamRefAcrossVersions(t *testing.T) {
	v1alpha1Repo := &configapi.Repository{ObjectMeta: metav1.ObjectMeta{Name: "blueprints", Namespace: "default"}}
	v1alpha2Repo := v1alpha1Repo.DeepCopy()
	v1alpha2Repo.Annotations = map[string]string{configapi.AnnotationKeyV1Alpha2Migration: configapi.AnnotationValueMigrationEnabled}
	v1alpha2Upstream := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "blueprints.basens.v1", Namespace: "default"},
		Spec: porchv1alpha2.PackageRevisionSpec{
			RepositoryName: "blueprints",
			PackageName:    "basens",
			WorkspaceName:  "v1",
			Lifecycle:      porchv1alpha2.PackageRevisionLifecyclePublished,
		},
	}

	tests := []struct {
		name          string
		upstream      string
		objects       []client.Object
		wantPackage   string // package looked up in the content cache; "" means no lookup
		wantWorkspace string
		lifecycle     string // lifecycle reported by the content cache; "" means not read
		wantNotFound  bool
		wantErr       string
	}{
		{
			name:          "v1alpha1 upstream",
			upstream:      "blueprints.basens.v1",
			objects:       []client.Object{v1alpha1Repo},
			wantPackage:   "basens",
			wantWorkspace: "v1",
			lifecycle:     "Published",
		},
		{
			name:          "nested v1alpha1 upstream",
			upstream:      "blueprints.infra.net.basens.v1",
			objects:       []client.Object{v1alpha1Repo},
			wantPackage:   "infra/net/basens",
			wantWorkspace: "v1",
			lifecycle:     "Published",
		},
		{
			name:          "v1alpha1 upstream with dots in the workspace",
			upstream:      "blueprints.basens.v1.2.3",
			objects:       []client.Object{v1alpha1Repo},
			wantPackage:   "basens",
			wantWorkspace: "v1.2.3",
			lifecycle:     "Published",
		},
		{
			name:          "unpublished v1alpha1 upstream",
			upstream:      "blueprints.basens.v1",
			objects:       []client.Object{v1alpha1Repo},
			wantPackage:   "basens",
			wantWorkspace: "v1",
			lifecycle:     "Draft",
			wantErr:       "must be published",
		},
		{
			name:          "v1alpha2 upstream",
			upstream:      "blueprints.basens.v1",
			objects:       []client.Object{v1alpha2Repo, v1alpha2Upstream},
			wantPackage:   "basens",
			wantWorkspace: "v1",
		},
		{
			name:         "missing v1alpha2 upstream",
			upstream:     "blueprints.basens.v1",
			objects:      []client.Object{v1alpha2Repo},
			wantNotFound: true,
			wantErr:      "failed to get upstream package",
		},
		{
			name:         "upstream name that is not repo.package.workspace",
			upstream:     "blueprints-basens-v1",
			wantNotFound: true,
			wantErr:      "failed to get upstream package",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			scheme := runtime.NewScheme()
			require.NoError(t, porchv1alpha2.AddToScheme(scheme))
			require.NoError(t, configapi.AddToScheme(scheme))

			contentAccess := mockrepository.NewMockPackageContentAccess(t)
			if tt.wantPackage != "" {
				content := mockrepository.NewMockPackageContent(t)
				contentAccess.EXPECT().GetPackageContent(mock.Anything,
					key.RepositoryKey{Namespace: "default", Name: "blueprints"}, tt.wantPackage, tt.wantWorkspace,
				).Return(content, nil)
				if tt.lifecycle != "" {
					content.EXPECT().Lifecycle(mock.Anything).Return(tt.lifecycle)
				}
				if tt.wantErr == "" {
					git := kptfilev1.GitLock{Repo: "https://example.com/blueprints.git", Directory: tt.wantPackage, Ref: "v1", Commit: "abc123"}
					content.EXPECT().GetResourceContents(mock.Anything).Return(map[string]string{
						"Kptfile": "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: basens\n",
					}, nil)
					content.EXPECT().GetLock(mock.Anything).Return(
						kptfilev1.Upstream{Type: kptfilev1.GitOrigin, Git: &kptfilev1.Git{Repo: git.Repo, Directory: git.Directory, Ref: git.Ref}},
						kptfilev1.Locator{Type: kptfilev1.GitOrigin, Git: &git}, nil)
				}
			}

			r := &PackageRevisionReconciler{
				Client:        fake.NewClientBuilder().WithScheme(scheme).WithObjects(tt.objects...).Build(),
				ContentAccess: contentAccess,
			}
			resources, err := r.clonePackage(ctx, &porchv1alpha2.PackageRevision{
				ObjectMeta: metav1.ObjectMeta{Name: "deploy.my-ns.v1", Namespace: "default"},
				Spec: porchv1alpha2.PackageRevisionSpec{
					PackageName: "my-ns",
					Source: &porchv1alpha2.PackageSource{CloneFrom: &porchv1alpha2.UpstreamPackage{
						UpstreamRef: &porchv1alpha2.PackageRevisionRef{Name: tt.upstream},
					}},
				},
			})
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				assert.Equal(t, tt.wantNotFound, apierrors.IsNotFound(err))
				return
			}
			require.NoError(t, err)

			kptfile, err := kptfileFromResources(resources)
			require.NoError(t, err)
			assert.Equal(t, "my-ns", kptfile.Name)
			assert.Equal(t, tt.upstream, kptfile.Upstream.Ref.Name)
			assert.Equal(t, "abc123", kptfile.UpstreamLock.Git.Commit)
		})
	}
}
