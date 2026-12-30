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
	"fmt"
	"strings"

	kptfilev1 "github.com/kptdev/kpt/api/kptfile/v1"
	"github.com/kptdev/kpt/pkg/lib/kptops"
	porchapi "github.com/kptdev/porch/api/porch"
	"github.com/kptdev/porch/api/porch/key"
	porchv1alpha2 "github.com/kptdev/porch/api/porch/v1alpha2"
	configapi "github.com/kptdev/porch/api/porchconfig/v1alpha1"
	"github.com/kptdev/porch/pkg/repository"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// clonePackage reads the source package referenced by CloneFrom and returns its resources
// with Kptfile upstream/upstreamLock updated.
// Currently only supports upstreamRef (registered repo). Raw git URL is not yet implemented.
func (r *PackageRevisionReconciler) clonePackage(ctx context.Context, pr *porchv1alpha2.PackageRevision) (map[string]string, error) {
	cloneFrom := r.getCloneFrom(pr)

	if cloneFrom.UpstreamRef != nil {
		return r.cloneFromUpstreamRef(ctx, pr, cloneFrom.UpstreamRef)
	}
	if cloneFrom.Git != nil {
		return r.cloneFromGit(ctx, pr, cloneFrom.Git)
	}
	return nil, fmt.Errorf("clone source must specify either upstreamRef or git")
}

func (r *PackageRevisionReconciler) cloneFromUpstreamRef(ctx context.Context, pr *porchv1alpha2.PackageRevision, ref *porchv1alpha2.PackageRevisionRef) (map[string]string, error) {
	content, err := r.getUpstreamContent(ctx, pr.Namespace, ref.Name)
	if err != nil {
		return nil, err
	}

	log.FromContext(ctx).V(1).Info("cloning from upstream ref", "upstream", ref.Name)

	resources, err := content.GetResourceContents(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to read upstream resources: %w", err)
	}

	upstream, lock, err := content.GetLock(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get upstream lock for %q: %w", ref.Name, err)
	}

	// Record the upstream PR name so a later upgrade resolves by name, not by the
	// git URL (which goes stale on rehome). Registered-repo clone only; applies to
	// both top-level and subpackage clones.
	upstream.Ref = &kptfilev1.UpstreamRef{Name: ref.Name}

	if err := kptops.UpdateKptfileUpstream(r.getClonePackagename(pr), resources, upstream, lock); err != nil {
		return nil, fmt.Errorf("failed to update Kptfile upstream: %w", err)
	}

	return resources, nil
}

// getUpstreamContent returns the content of the published upstream package revision with the given name.
func (r *PackageRevisionReconciler) getUpstreamContent(ctx context.Context, namespace, name string) (repository.PackageContent, error) {
	var sourcePR porchv1alpha2.PackageRevision
	if err := r.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &sourcePR); err != nil {
		err = fmt.Errorf("failed to get upstream package %q: %w", name, err)
		if apierrors.IsNotFound(err) {
			return r.getV1Alpha1UpstreamContent(ctx, namespace, name, err)
		}
		return nil, err
	}

	if !porchv1alpha2.LifecycleIsPublished(sourcePR.Spec.Lifecycle) {
		return nil, fmt.Errorf("upstream package %q must be published", name)
	}

	repoKey := key.RepositoryKey{Namespace: namespace, Name: sourcePR.Spec.RepositoryName}
	content, err := r.ContentAccess.GetPackageContent(ctx, repoKey, sourcePR.Spec.PackageName, sourcePR.Spec.WorkspaceName)
	if err != nil {
		return nil, fmt.Errorf("failed to get upstream package content: %w", err)
	}
	return content, nil
}

// getV1Alpha1UpstreamContent looks an upstream up in the content cache, as packages in v1alpha1
// repositories have no v1alpha2 PackageRevision. It returns notFoundErr if name does not
// belong to a v1alpha1 repository.
func (r *PackageRevisionReconciler) getV1Alpha1UpstreamContent(ctx context.Context, namespace, name string, notFoundErr error) (repository.PackageContent, error) {
	prKey, err := key.PkgRevK8sName2Key(namespace, name)
	if err != nil {
		return nil, notFoundErr
	}

	var repo configapi.Repository
	if err := r.Get(ctx, client.ObjectKey{Namespace: namespace, Name: prKey.RKey().Name}, &repo); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, notFoundErr
		}
		return nil, fmt.Errorf("failed to get repository of upstream package %q: %w", name, err)
	}
	if repo.Annotations[configapi.AnnotationKeyV1Alpha2Migration] == configapi.AnnotationValueMigrationEnabled {
		return nil, notFoundErr
	}

	content, err := r.ContentAccess.GetPackageContent(ctx, prKey.RKey(), prKey.PKey().ToPkgPathname(), prKey.WorkspaceName)
	if err != nil {
		return nil, fmt.Errorf("failed to get upstream package content: %w", err)
	}
	if !porchv1alpha2.LifecycleIsPublished(porchv1alpha2.PackageRevisionLifecycle(content.Lifecycle(ctx))) {
		return nil, fmt.Errorf("upstream package %q must be published", name)
	}
	return content, nil
}

func (r *PackageRevisionReconciler) cloneFromGit(ctx context.Context, pr *porchv1alpha2.PackageRevision, gitSpec *porchv1alpha2.GitPackage) (map[string]string, error) {
	log.FromContext(ctx).V(1).Info("cloning from git", "repo", gitSpec.Repo, "ref", gitSpec.Ref, "directory", gitSpec.Directory)
	resources, lock, err := r.ExternalPackageFetcher.FetchExternalGitPackage(ctx, gitSpec, pr.Namespace)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch from git: %w", err)
	}

	if err := kptops.UpdateKptfileUpstream(r.getClonePackagename(pr), resources, kptfilev1.Upstream{
		Type: kptfilev1.GitOrigin,
		Git: &kptfilev1.Git{
			Repo:      lock.Repo,
			Directory: lock.Directory,
			Ref:       lock.Ref,
		},
	}, kptfilev1.Locator{
		Type: kptfilev1.GitOrigin,
		Git:  &lock,
	}); err != nil {
		return nil, fmt.Errorf("failed to update Kptfile upstream: %w", err)
	}

	return resources, nil
}

// getCloneFrom returns the upstream package for a clone. For subpackage clones it reads from
// SubpackageOperation; for top-level clones it reads from Source.
func (r *PackageRevisionReconciler) getCloneFrom(pr *porchv1alpha2.PackageRevision) *porchv1alpha2.UpstreamPackage {
	if pr.Spec.SubpackageOperation != nil && pr.Spec.SubpackageOperation.CloneFrom != nil {
		return pr.Spec.SubpackageOperation.CloneFrom
	}
	return pr.Spec.Source.CloneFrom
}

// getClonePackagename returns the Kptfile name for a clone. For subpackage clones this is the
// dot-separated full subpackage path (matching v1alpha1 behaviour via ComposeSubpkgObjName).
// For top-level clones it is the package name.
func (r *PackageRevisionReconciler) getClonePackagename(pr *porchv1alpha2.PackageRevision) string {
	if pr.Spec.SubpackageOperation != nil && pr.Spec.SubpackageOperation.CloneFrom != nil {
		name, err := porchapi.ComposeSubpkgObjName(pr.Spec.SubpackageOperation.SubpackageDir)
		if err != nil {
			return strings.ReplaceAll(pr.Spec.SubpackageOperation.SubpackageDir, "/", ".")
		}
		return name
	}
	return pr.Spec.PackageName
}
