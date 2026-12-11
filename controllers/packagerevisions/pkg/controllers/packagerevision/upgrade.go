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
	"path"
	"strings"

	kptfilev1 "github.com/kptdev/kpt/api/kptfile/v1"
	"github.com/kptdev/kpt/pkg/lib/kptops"
	porchapi "github.com/kptdev/porch/api/porch"
	porchv1alpha2 "github.com/kptdev/porch/api/porch/v1alpha2"
	apiutil "github.com/kptdev/porch/api/util"
	"github.com/kptdev/porch/pkg/repository"
	porchutil "github.com/kptdev/porch/pkg/util"
	pkgerrors "github.com/pkg/errors"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// upgradePackage performs a 3-way merge between the old upstream, new upstream,
// and current local package, then updates the Kptfile upstream/upstreamLock to
// point at the new upstream.
func (r *PackageRevisionReconciler) upgradePackage(ctx context.Context, pr *porchv1alpha2.PackageRevision) (map[string]string, error) {
	upgrade := r.getUpgrade(pr)

	log := log.FromContext(ctx)
	log.V(1).Info("upgrading package", "oldUpstream", upgrade.OldUpstream.Name,
		"newUpstream", upgrade.NewUpstream.Name, "current", upgrade.CurrentPackage.Name)

	strategy := string(upgrade.Strategy)
	if strategy == "" {
		strategy = string(porchv1alpha2.ResourceMerge)
	}

	// Pass the subpackage dir from the operation being reconciled (pr), not from
	// currentPR. Completed subpackage operations remain in spec, so if currentPR
	// itself had a SubpackageOperation, using currentPR's spec would incorrectly
	// extract only that subpackage's resources for a subsequent whole-package upgrade.
	subpackageDir := upgradeSubpackageDir(pr)

	// This check needs no lookups, so it runs before any are made.
	if subpackageDir != "" {
		if err := validateSubpackageCurrentPackage(pr, upgrade); err != nil {
			return nil, pkgerrors.Wrap(err, errInvalidUpstreamReference)
		}
	}

	currentPR, err := r.getPackageRevisionForUpgrade(ctx, pr)
	if err != nil {
		return nil, pkgerrors.Wrapf(err, "current package")
	}
	currentResources, err := r.getPackageResourcesForUpgrade(ctx, currentPR, subpackageDir)
	if err != nil {
		return nil, pkgerrors.Wrapf(err, "failed to read package resources for upgrade")
	}
	// TODO(rebase): becomes getOldUpstream(ctx, pr.Namespace, currentResources[kptfilev1.KptFileName]).
	currentUpstreamPR, err := r.getPublishedPackageRevision(ctx, pr.Namespace, upgrade.OldUpstream.Name)
	if err != nil {
		return nil, pkgerrors.Wrapf(err, "old upstream")
	}
	targetUpstreamPR, err := r.getPublishedPackageRevision(ctx, pr.Namespace, upgrade.NewUpstream.Name)
	if err != nil {
		return nil, pkgerrors.Wrapf(err, "new upstream")
	}
	if subpackageDir == "" {
		err = r.validateUpgradeUpstreams(ctx, upgrade, currentUpstreamPR, targetUpstreamPR, currentPR)
	} else {
		err = validateSubpackageUpgradeUpstreams(upgrade, currentUpstreamPR, targetUpstreamPR, subpackageDir, currentResources)
	}
	if err != nil {
		return nil, pkgerrors.Wrap(err, errInvalidUpstreamReference)
	}

	// Read content and resources. Retain new upstream content for lock extraction.
	currentUpstreamResources, err := r.getPackageResources(ctx, currentUpstreamPR)
	if err != nil {
		return nil, pkgerrors.Wrapf(err, "failed to read old upstream resources")
	}
	targetUpstreamContent, targetUpstreamResources, err := r.getPackageContentAndResources(ctx, targetUpstreamPR)
	if err != nil {
		return nil, pkgerrors.Wrapf(err, "failed to read new upstream resources")
	}

	// Workaround for kpt bug: fast-forward's hasKfDiff strips Upstream and
	// UpstreamLock but not Status, so the Rendered condition written by kpt
	// render is treated as a local modification. Only strip for fast-forward
	// since other strategies need status for the 3-way merge.
	if strategy == string(porchv1alpha2.FastForward) {
		currentResources = copyResources(currentResources)
		stripKptfileStatus(currentResources)
	}

	// 3-way merge.
	updated, err := (&repository.DefaultPackageUpdater{}).Update(ctx,
		repository.PackageResources{Contents: currentResources},
		repository.PackageResources{Contents: currentUpstreamResources},
		repository.PackageResources{Contents: targetUpstreamResources},
		strategy,
	)
	if err != nil {
		return nil, pkgerrors.Wrapf(err, "3-way merge failed")
	}

	// Update Kptfile upstream/upstreamLock to point at new upstream.
	newUpstream, newUpstreamLock, err := targetUpstreamContent.GetLock(ctx)
	if err != nil {
		return nil, pkgerrors.Wrapf(err, "failed to get new upstream lock")
	}
	// GetLock does not set Ref; carry the new upstream PR name forward so the
	// rehome-safe reference survives upgrades, not just the initial clone.
	newUpstream.Ref = &kptfilev1.UpstreamRef{Name: targetUpstreamPR.Name}
	// For subpackage upgrades use the dot-separated subpackage name, matching v1alpha1 behaviour.
	kptfileName, err := upgradeKptfileName(pr)
	if err != nil {
		return nil, err
	}
	if err := kptops.UpdateKptfileUpstream(kptfileName, updated.Contents, newUpstream, newUpstreamLock); err != nil {
		return nil, pkgerrors.Wrapf(err, "failed to update Kptfile upstream")
	}

	// Add merge-key comments to newly added resources.
	result, err := ensureMergeKey(updated.Contents)
	if err != nil {
		// Non-fatal — log and return unmodified resources.
		log.V(1).Info("merge-key annotation failed, using unmodified resources")
		result = updated.Contents
	}

	return result, nil
}

// upgradeSubpackageDir returns the subpackage directory when pr is a subpackage
// upgrade, and an empty string for a whole-package upgrade.
func upgradeSubpackageDir(pr *porchv1alpha2.PackageRevision) string {
	if pr.Spec.SubpackageOperation != nil && pr.Spec.SubpackageOperation.Upgrade != nil {
		return pr.Spec.SubpackageOperation.SubpackageDir
	}
	return ""
}

// upgradeKptfileName returns the name used when updating the Kptfile upstream.
// Subpackage upgrades use the dot-separated subpackage name, matching v1alpha1 behaviour.
func upgradeKptfileName(pr *porchv1alpha2.PackageRevision) (string, error) {
	dir := upgradeSubpackageDir(pr)
	if dir == "" {
		return pr.Spec.PackageName, nil
	}
	name, err := porchapi.ComposeSubpkgObjName(dir)
	if err != nil {
		return "", pkgerrors.Wrapf(err, "invalid subpackage directory %q", dir)
	}
	return name, nil
}

// errInvalidUpstreamReference prefixes every error produced by the upgrade
// reference validation, matching the v1alpha1 wording.
const errInvalidUpstreamReference = "invalid upstream package reference"

// packageGitOrigin identifies a published package revision in git: the
// repository, the full package path within it, and the revision number. It is
// compared field by field with !=, never with wildcard semantics, so an empty
// field cannot match "anything".
type packageGitOrigin struct {
	repoURL  string
	pkgPath  string
	revision int
}

// validateUpgradeUpstreams checks, for a whole-package upgrade, that the
// upstream references in the request belong to the package that currentPR was
// derived from:
//   - the new upstream is a revision of the same package as the old upstream
//   - the old upstream is the revision currentPR was derived from
//
// The origin is taken from currentPR.Spec.Source, which the server records and
// which is immutable, never from the user-editable Kptfile. Where the source
// records no upstream name (a raw git clone, a package without a source, or a
// copy whose source has been deleted) the upstream lock of currentPR is compared
// with the location of the old upstream instead.
//
// ForceUpgrade skips the validation.
func (r *PackageRevisionReconciler) validateUpgradeUpstreams(ctx context.Context, upgrade *porchv1alpha2.PackageUpgradeSpec, currentUpstreamPr, targetUpstreamPr, currentPR *porchv1alpha2.PackageRevision) error {
	if upgrade.ForceUpgrade {
		return nil
	}

	if err := validateSamePackage(currentUpstreamPr, targetUpstreamPr); err != nil {
		return err
	}

	currentPrUpstreamName, err := r.findUpstreamNameFromSource(ctx, currentPR)
	if err != nil {
		return err
	}
	if currentPrUpstreamName != "" {
		// A name identifies repository, package, workspace and revision together,
		// and does not change when a repository is rehomed.
		return validateCurrentUpstreamName(currentUpstreamPr, currentPrUpstreamName)
	}

	lock := currentPR.Status.UpstreamLock
	if lock == nil || lock.Git == nil {
		return fmt.Errorf("upstream source not found for package revision %q: no clone or upgrade source was found in its source spec, and it has no upstream lock",
			currentPR.Name)
	}
	currentPrUpstreamOrigin, err := resolveGitOriginFromLock(lock.Git)
	if err != nil {
		return pkgerrors.Wrapf(err, "error finding the upstream of package revision %q from its upstream lock", currentPR.Name)
	}
	return validateCurrentUpstreamOrigin(currentUpstreamPr, currentPrUpstreamOrigin)
}

// validateSubpackageCurrentPackage checks that the current package of a
// subpackage upgrade is the package revision being upgraded. A subpackage
// upgrade rewrites the subpackage inside pr itself, so using any other draft as
// the local side of the merge would pull another package's content into pr.
// ForceUpgrade skips the check, as documented on PackageUpgradeSpec.
func validateSubpackageCurrentPackage(pr *porchv1alpha2.PackageRevision, upgrade *porchv1alpha2.PackageUpgradeSpec) error {
	if upgrade.ForceUpgrade {
		return nil
	}
	if upgrade.CurrentPackage.Name != pr.Name {
		return fmt.Errorf("current package %q, specified in subpackage upgrade request, is not the package revision being upgraded (%q)",
			upgrade.CurrentPackage.Name, pr.Name)
	}
	return nil
}

// validateSubpackageUpgradeUpstreams checks, for a subpackage upgrade, that the
// upstream references in the request belong to the upstream the subpackage was
// cloned from. subpackageResources are the subpackage's resources, as returned
// by getPackageResourcesForUpgrade.
//
// As in v1alpha1 the origin is read from the subpackage's own Kptfile upstream,
// which is user-editable and so a weaker source than the spec.source used for
// whole-package upgrades. Two forms of the upstream are handled:
//   - upstream.ref.name, written on clone and carried forward by upgrades, names
//     the upstream package revision and is unaffected by repository rehoming
//   - otherwise (subpackages cloned before the name was recorded, migrated from
//     v1alpha1, or cloned from a git URL) upstream.git is compared with the
//     location of the old upstream. This comparison can reject a valid request
//     after a repository rehome if the Kptfile still holds the previous URL.
//
// ForceUpgrade skips the validation.
func validateSubpackageUpgradeUpstreams(upgrade *porchv1alpha2.PackageUpgradeSpec, oldUpstream, newUpstream *porchv1alpha2.PackageRevision, subpackageDir string, subpackageResources map[string]string) error {
	if upgrade.ForceUpgrade {
		return nil
	}

	if err := validateSamePackage(oldUpstream, newUpstream); err != nil {
		return err
	}

	kptfile, err := kptfileFromResources(subpackageResources)
	if err != nil {
		return pkgerrors.Wrapf(err, "could not read the Kptfile of subpackage %q", subpackageDir)
	}
	upstream := kptfile.Upstream
	if upstream != nil && upstream.Ref != nil && upstream.Ref.Name != "" {
		return validateCurrentUpstreamName(oldUpstream, upstream.Ref.Name)
	}
	if upstream == nil || upstream.Git == nil {
		return fmt.Errorf("subpackage %q has no upstream source", subpackageDir)
	}

	localOrigin, err := resolveGitOriginFromKptfile(upstream.Git)
	if err != nil {
		return pkgerrors.Wrapf(err, "error finding the upstream of subpackage %q", subpackageDir)
	}
	return validateCurrentUpstreamOrigin(oldUpstream, localOrigin)
}

// validateSamePackage checks that the new upstream is a revision of the same
// package, in the same repository, as the old upstream.
func validateSamePackage(oldUpstream, newUpstream *porchv1alpha2.PackageRevision) error {
	if oldUpstream.Spec.RepositoryName != newUpstream.Spec.RepositoryName ||
		oldUpstream.Spec.PackageName != newUpstream.Spec.PackageName {
		return fmt.Errorf("new upstream %q (package %q in repository %q) is not a revision of the same package as old upstream %q (package %q in repository %q)",
			newUpstream.Name, newUpstream.Spec.PackageName, newUpstream.Spec.RepositoryName,
			oldUpstream.Name, oldUpstream.Spec.PackageName, oldUpstream.Spec.RepositoryName)
	}
	return nil
}

// findUpstreamNameFromSource walks spec.source, following, if applicable, the chain of copy sources, to find the
// name of the upstream package revision that pr was derived from. It returns ""
// if the source records no upstream name: no source, init, a raw git clone, or
// a copy whose source no longer exists.
func (r *PackageRevisionReconciler) findUpstreamNameFromSource(ctx context.Context, pr *porchv1alpha2.PackageRevision) (string, error) {
	visited := map[string]bool{}
	for {
		if visited[pr.Name] {
			return "", fmt.Errorf("cycle in the copy sources of package revision %q", pr.Name)
		}
		visited[pr.Name] = true

		source := pr.Spec.Source
		switch {
		case source == nil:
			return "", nil
		case source.CloneFrom != nil && source.CloneFrom.UpstreamRef != nil:
			return source.CloneFrom.UpstreamRef.Name, nil
		case source.Upgrade != nil:
			return source.Upgrade.NewUpstream.Name, nil
		case source.CopyFrom != nil:
			var copied porchv1alpha2.PackageRevision
			err := r.Get(ctx, client.ObjectKey{Namespace: pr.Namespace, Name: source.CopyFrom.Name}, &copied)
			if apierrors.IsNotFound(err) {
				return "", nil
			}
			if err != nil {
				return "", pkgerrors.Wrapf(err, "failed to get copy source %q of package revision %q", source.CopyFrom.Name, pr.Name)
			}
			pr = &copied
		default:
			return "", nil
		}
	}
}

// validateCurrentUpstreamName checks that the old upstream is the named package revision.
func validateCurrentUpstreamName(oldUpstream *porchv1alpha2.PackageRevision, expectedName string) error {
	if oldUpstream.Name != expectedName {
		return fmt.Errorf("current upstream package revision %q, specified in upgrade request, does not match the actual (local) upstream package revision %q",
			oldUpstream.Name, expectedName)
	}
	return nil
}

// validateCurrentUpstreamOrigin checks that the old upstream is located where the
// local package records its upstream: same repository, package and revision.
func validateCurrentUpstreamOrigin(oldUpstream *porchv1alpha2.PackageRevision, localOrigin packageGitOrigin) error {
	lock := oldUpstream.Status.SelfLock
	if lock == nil || lock.Git == nil {
		return fmt.Errorf("current upstream package revision %q, specified in upgrade request, has no git location to compare with the actual (local) upstream",
			oldUpstream.Name)
	}
	oldOrigin, err := resolveGitOriginFromLock(lock.Git)
	if err != nil {
		return pkgerrors.Wrapf(err, "error finding the git location of current upstream package revision %q", oldUpstream.Name)
	}

	if oldOrigin.repoURL != localOrigin.repoURL {
		return fmt.Errorf("current upstream repository %q, specified in upgrade request, does not match the actual (local) upstream repository %q",
			oldOrigin.repoURL, localOrigin.repoURL)
	}
	if oldOrigin.pkgPath != localOrigin.pkgPath {
		return fmt.Errorf("current upstream package %q, specified in upgrade request, does not match the actual (local) upstream package %q",
			oldOrigin.pkgPath, localOrigin.pkgPath)
	}
	if oldOrigin.revision != localOrigin.revision {
		return fmt.Errorf("current upstream revision (v%d), specified in upgrade request, does not match the actual (local) upstream revision (v%d)",
			oldOrigin.revision, localOrigin.revision)
	}
	return nil
}

// resolveGitOriginFromLock and resolveGitOriginFromKptfile turn a git location into a
// packageGitOrigin. The location may come from a Kptfile upstream, an upstream
// lock or a package revision's selfLock; all three are written from the same
// git lock, so parsing every side of a comparison the same way keeps them in
// agreement on the repository directory and the .git suffix. Only references
// managed by Porch (git ref "<repository directory>/<package path>/vN") can
// be resolved.
func resolveGitOriginFromLock(lock *porchv1alpha2.GitLock) (packageGitOrigin, error) {
	return resolveGitOriginFromKptfile(&kptfilev1.Git{Repo: lock.Repo, Directory: lock.Directory, Ref: lock.Ref})
}
func resolveGitOriginFromKptfile(git *kptfilev1.Git) (packageGitOrigin, error) {
	repo, directory, ref := git.Repo, git.Directory, git.Ref

	repoSpec, pkg, pkgRef, isManaged, err := porchutil.GetRepoPackageRefFromUpstream(&kptfilev1.Upstream{
		Git: git,
	})
	if err != nil {
		return packageGitOrigin{}, pkgerrors.Wrapf(err, "could not resolve git location (repo %q, directory %q, ref %q)", repo, directory, ref)
	}
	if !isManaged {
		return packageGitOrigin{}, fmt.Errorf("git ref %q of directory %q is not managed by Porch (expected format \"<directory>/vN\")", ref, directory)
	}

	revision := apiutil.Revision2Int(pkgRef)
	if revision < 1 {
		return packageGitOrigin{}, fmt.Errorf("git ref %q of directory %q has an invalid revision (expected format \"<directory>/vN\")", ref, directory)
	}

	return packageGitOrigin{
		repoURL:  repoSpec.Git.Repo,
		pkgPath:  path.Join(strings.Trim(repoSpec.Git.Directory, "/"), strings.ReplaceAll(pkg, ".", "/")),
		revision: revision,
	}, nil
}

// getUpgrade returns the upgrade spec for a source upgrade or a subpackage operation upgrade.
func (r *PackageRevisionReconciler) getUpgrade(pr *porchv1alpha2.PackageRevision) *porchv1alpha2.PackageUpgradeSpec {
	if pr.Spec.SubpackageOperation != nil && pr.Spec.SubpackageOperation.Upgrade != nil {
		return pr.Spec.SubpackageOperation.Upgrade
	}
	return pr.Spec.Source.Upgrade
}

// getPackageRevisionForUpgrade returns the current package revision to use as the local side of the 3-way merge.
func (r *PackageRevisionReconciler) getPackageRevisionForUpgrade(ctx context.Context, pr *porchv1alpha2.PackageRevision) (*porchv1alpha2.PackageRevision, error) {
	if pr.Spec.SubpackageOperation != nil && pr.Spec.SubpackageOperation.Upgrade != nil {
		return r.getDraftPackageRevision(ctx, pr.Namespace, pr.Spec.SubpackageOperation.Upgrade.CurrentPackage.Name)
	}
	return r.getPublishedPackageRevision(ctx, pr.Namespace, pr.Spec.Source.Upgrade.CurrentPackage.Name)
}

// getPackageResourcesForUpgrade returns the resources to use as the local side of the 3-way merge.
// For subpackage upgrades, only the resources under subpackageDir are returned (with the prefix stripped),
// matching the v1alpha1 behaviour. subpackageDir must come from the operation being reconciled, not from pr.
func (r *PackageRevisionReconciler) getPackageResourcesForUpgrade(ctx context.Context, pr *porchv1alpha2.PackageRevision, subpackageDir string) (map[string]string, error) {
	currentResources, err := r.getPackageResources(ctx, pr)
	if err != nil {
		return nil, pkgerrors.Wrapf(err, "failed to read current resources")
	}

	if subpackageDir == "" {
		return currentResources, nil
	}

	subpackageResources := make(map[string]string)
	for k, v := range currentResources {
		if trimmed, ok := strings.CutPrefix(k, subpackageDir+"/"); ok {
			subpackageResources[trimmed] = v
		}
	}

	if len(subpackageResources) == 0 {
		return nil, fmt.Errorf("subpackage %q not found in package", subpackageDir)
	}
	if _, ok := subpackageResources[kptfilev1.KptFileName]; !ok {
		return nil, fmt.Errorf("subpackage %q is missing Kptfile", subpackageDir)
	}

	return subpackageResources, nil
}
