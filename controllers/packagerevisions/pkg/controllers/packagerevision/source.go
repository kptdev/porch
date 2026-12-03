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

	"github.com/kptdev/kpt/pkg/kptpkg"
	"github.com/kptdev/kpt/pkg/printer"
	"github.com/kptdev/kpt/pkg/printer/fake"
	"github.com/kptdev/porch/api/porch/key"
	porchv1alpha2 "github.com/kptdev/porch/api/porch/v1alpha2"
	configapi "github.com/kptdev/porch/api/porchconfig/v1alpha1"
	pkgerrors "github.com/pkg/errors"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/kustomize/kyaml/filesys"
)

// reconcileSource handles one-time package creation from spec.source.
func (r *PackageRevisionReconciler) reconcileSource(ctx context.Context, pr *porchv1alpha2.PackageRevision, repoKey key.RepositoryKey) (*ctrl.Result, error) {
	var err error
	sourceOperationType, action := r.selectPackageSourceAction(pr)
	if sourceOperationType != "no-op" && action != nil {
		defer measureCreateSourceOperation(ctx, pr, sourceOperationType)(&err)
	}

	// Skip if already created or no source to apply (same conditions as applySource).
	if pr.Status.CreationSource != "" || pr.Spec.Source == nil {
		return nil, nil
	}

	// Reject source on non-migrated repos before any work; backstops the webhook.
	err = r.verifyRepoMigrated(ctx, repoKey)
	if err != nil {
		return nil, r.setFailedConditionsAndLog(ctx, pr, "", err)
	}

	resources, err := r.applySource(ctx, pr)
	if err != nil {
		return r.requeueOrFailSource(ctx, pr, sourceOperationType, err)
	}
	if resources == nil {
		return nil, nil
	}

	log := log.FromContext(ctx)
	log.Info("applying operation", "type", sourceOperationType, "name", pr.Name)

	// TODO: CreateNewDraft always receives lifecycle=Draft — consider removing the lifecycle parameter from the interface.
	draft, err := r.ContentCache.CreateNewDraft(ctx, repoKey, pr.Spec.PackageName, pr.Spec.WorkspaceName, string(porchv1alpha2.PackageRevisionLifecycleDraft))
	if err != nil {
		return nil, r.setFailedConditionsAndLog(ctx, pr, sourceOperationType, pkgerrors.Wrapf(err, "create draft"))
	}

	// having separate lines for assign & return ensures err is available to the deferred telemetry call above
	result, err := r.finalizeDraftAndUpdateStatus(ctx, pr, repoKey, draft, resources, sourceOperationType, "")

	return result, err
}

// verifyRepoMigrated errors if the target repo lacks the v1alpha2-migration annotation.
func (r *PackageRevisionReconciler) verifyRepoMigrated(ctx context.Context, repoKey key.RepositoryKey) error {
	var repo configapi.Repository
	if err := r.Get(ctx, types.NamespacedName{Namespace: repoKey.Namespace, Name: repoKey.Name}, &repo); err != nil {
		return fmt.Errorf("get repository %s/%s: %w", repoKey.Namespace, repoKey.Name, err)
	}
	if repo.Annotations[configapi.AnnotationKeyV1Alpha2Migration] != configapi.AnnotationValueMigrationEnabled {
		return fmt.Errorf("repository %s/%s not enabled for v1alpha2", repoKey.Namespace, repoKey.Name)
	}
	return nil
}

func (r *PackageRevisionReconciler) selectPackageSourceAction(pr *porchv1alpha2.PackageRevision) (string, prResourceOperation) {
	if pr.Status.CreationSource != "" {
		return "no-op", noOp
	}
	if pr.Spec.Source == nil {
		return "no-op", noOp
	}

	switch {
	case pr.Spec.Source.Init != nil:
		return "init", initPackage
	case pr.Spec.Source.CloneFrom != nil:
		return "clone", r.clonePackage
	case pr.Spec.Source.CopyFrom != nil:
		return "copy", r.copyPackage
	case pr.Spec.Source.Upgrade != nil:
		return "upgrade", r.upgradePackage
	default:
		return "", nil
	}
}

func initPackage(ctx context.Context, pr *porchv1alpha2.PackageRevision) (map[string]string, error) {
	fs := filesys.MakeFsInMemory()
	pkgPath := "/"
	pkgName := pr.Spec.PackageName
	spec := pr.Spec.Source.Init

	if err := fs.Mkdir(pkgPath); err != nil {
		return nil, err
	}

	init := kptpkg.DefaultInitializer{}
	if err := init.Initialize(printer.WithContext(ctx, &fake.Printer{}), fs, kptpkg.InitOptions{
		PkgPath:  pkgPath,
		PkgName:  pkgName,
		Desc:     spec.Description,
		Keywords: spec.Keywords,
		Site:     spec.Site,
	}); err != nil {
		return nil, fmt.Errorf("failed to initialize pkg %q: %w", pkgName, err)
	}

	return readFsToMap(fs)
}

// copyPackage reads the source package referenced by CopyFrom and returns its resources.
// Validates the source is from the same repository and is published.
func (r *PackageRevisionReconciler) copyPackage(ctx context.Context, pr *porchv1alpha2.PackageRevision) (map[string]string, error) {
	log := log.FromContext(ctx)
	sourceRef := pr.Spec.Source.CopyFrom

	var sourcePR porchv1alpha2.PackageRevision
	if err := r.Get(ctx, client.ObjectKey{Namespace: pr.Namespace, Name: sourceRef.Name}, &sourcePR); err != nil {
		return nil, fmt.Errorf("failed to get source package %q: %w", sourceRef.Name, err)
	}

	if sourcePR.Spec.RepositoryName != pr.Spec.RepositoryName {
		return nil, fmt.Errorf("source package must be from same repository %q, got %q", pr.Spec.RepositoryName, sourcePR.Spec.RepositoryName)
	}
	if sourcePR.Spec.PackageName != pr.Spec.PackageName {
		return nil, fmt.Errorf("source package must be same package %q, got %q", pr.Spec.PackageName, sourcePR.Spec.PackageName)
	}
	if !porchv1alpha2.LifecycleIsPublished(sourcePR.Spec.Lifecycle) {
		return nil, fmt.Errorf("source package %q must be published", sourceRef.Name)
	}

	log.V(1).Info("copying from source", "source", sourceRef.Name)
	repoKey := key.RepositoryKey{Namespace: pr.Namespace, Name: pr.Spec.RepositoryName}
	content, err := r.ContentCache.GetPackageContent(ctx, repoKey, sourcePR.Spec.PackageName, sourcePR.Spec.WorkspaceName)
	if err != nil {
		return nil, fmt.Errorf("failed to get source package content: %w", err)
	}

	return content.GetResourceContents(ctx)
}

// applySource executes the package creation source and returns the resulting resources.
// Returns nil, nil if no source needs to be applied (package already created).
func (r *PackageRevisionReconciler) applySource(ctx context.Context, pr *porchv1alpha2.PackageRevision) (map[string]string, error) {
	_, action := r.selectPackageSourceAction(pr)
	if action == nil {
		return nil, fmt.Errorf("source has no fields set")
	}

	resources, err := action(ctx, pr)
	return resources, err
}
