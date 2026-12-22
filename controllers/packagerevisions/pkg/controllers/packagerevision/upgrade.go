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
	"path"
	"strings"

	kptfilev1 "github.com/kptdev/kpt/api/kptfile/v1"
	"github.com/kptdev/kpt/pkg/kptfile/kptfileutil"
	"github.com/kptdev/kpt/pkg/lib/kptops"
	porchapi "github.com/kptdev/porch/api/porch"
	porchv1alpha2 "github.com/kptdev/porch/api/porch/v1alpha2"
	configapi "github.com/kptdev/porch/api/porchconfig/v1alpha1"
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

	strategy := string(upgrade.Strategy)
	if strategy == "" {
		strategy = string(porchv1alpha2.ResourceMerge)
	}

	// Pass the subpackage dir from the operation being reconciled (pr), not from
	// currentPR. Completed subpackage operations remain in spec, so if currentPR
	// itself had a SubpackageOperation, using currentPR's spec would incorrectly
	// extract only that subpackage's resources for a subsequent whole-package upgrade.
	subpackageDir := upgradeSubpackageDir(pr)

	if subpackageDir != "" {
		if err := validateSubpackageCurrentPackage(pr, upgrade); err != nil {
			return nil, pkgerrors.Wrap(err, errInvalidUpstream)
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
	currentUpstreamPR, err := r.getCurrentUpstream(ctx, pr.Namespace, currentResources[kptfilev1.KptFileName])
	if err != nil {
		return nil, pkgerrors.Wrapf(err, "old upstream")
	}
	targetUpstreamPR, err := r.getPublishedPackageRevision(ctx, pr.Namespace, upgrade.NewUpstream.Name)
	if err != nil {
		return nil, pkgerrors.Wrapf(err, "new upstream")
	}
	if subpackageDir == "" {
		err = r.validateUpgradeUpstreams(ctx, upgrade, currentUpstreamPR, targetUpstreamPR, currentPR)
	} else if !upgrade.ForceUpgrade {
		// The subpackage Kptfile is the only record of its upstream, and
		// currentUpstreamPR was just read from it.
		err = validateSamePackage(currentUpstreamPR, targetUpstreamPR)
	}
	if err != nil {
		return nil, pkgerrors.Wrap(err, errInvalidUpstream)
	}

	log := log.FromContext(ctx)
	log.V(1).Info("upgrading package", "currentUpstream", currentUpstreamPR.Name,
		"targetUpstream", targetUpstreamPR.Name, "current", currentPR.Name)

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

const errInvalidUpstream = "invalid upstream package reference"

// packageGitOrigin is the git location of a package revision: repository URL,
// package path within the repository, and revision. It is compared exactly, with
// no wildcards.
type packageGitOrigin struct {
	repoURL  string
	pkgPath  string
	revision int
}

// validateUpgradeUpstreams checks that:
//   - the new upstream is a revision of the same package as the old upstream
//   - the old upstream is what currentPR was derived from, per its immutable `spec.source`
//   - or, if `spec.source` records no upstream name, its upstream lock (see validateRecordedOrigin)
//
// Setting `ForceUpgrade: true` skips these checks.
func (r *PackageRevisionReconciler) validateUpgradeUpstreams(ctx context.Context, upgrade *porchv1alpha2.PackageUpgradeSpec, currentUpstreamPr, targetUpstreamPr, currentPR *porchv1alpha2.PackageRevision) error {
	if upgrade.ForceUpgrade {
		return nil
	}

	if err := validateSamePackage(currentUpstreamPr, targetUpstreamPr); err != nil {
		return err
	}

	currentPrUpstreamName, isRawGitClone, err := r.findUpstreamNameFromSource(ctx, currentPR)
	if err != nil {
		return err
	}
	if currentPrUpstreamName != "" {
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
	return r.validateRecordedOrigin(ctx, currentUpstreamPr, currentPrUpstreamOrigin, lock.Git.Directory, isRawGitClone)
}

// validateSubpackageCurrentPackage checks that the current package of a
// subpackage upgrade is pr itself, as the merge result is written to pr.
func validateSubpackageCurrentPackage(pr *porchv1alpha2.PackageRevision, upgrade *porchv1alpha2.PackageUpgradeSpec) error {
	if upgrade.CurrentPackage.Name != pr.Name {
		return fmt.Errorf("current package %q, specified in subpackage upgrade request, is not the package revision being upgraded (%q)",
			upgrade.CurrentPackage.Name, pr.Name)
	}
	return nil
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

// findUpstreamNameFromSource returns the name of the upstream package revision
// pr was derived from, following copy sources, or "" if its source records none
// (no source, init, a git clone, or a deleted copy source). isRawGitClone is true
// for a clone from a git URL, whose recorded directory is relative to the
// repository root.
func (r *PackageRevisionReconciler) findUpstreamNameFromSource(ctx context.Context, pr *porchv1alpha2.PackageRevision) (upstreamName string, isRawGitClone bool, err error) {
	visited := map[string]bool{}
	for {
		if visited[pr.Name] {
			return "", false, fmt.Errorf("cycle in the copy sources of package revision %q", pr.Name)
		}
		visited[pr.Name] = true

		source := pr.Spec.Source
		switch {
		case source == nil:
			return "", false, nil
		case source.CloneFrom != nil && source.CloneFrom.UpstreamRef != nil:
			return source.CloneFrom.UpstreamRef.Name, false, nil
		case source.CloneFrom != nil && source.CloneFrom.Git != nil:
			return "", true, nil
		case source.Upgrade != nil:
			return source.Upgrade.NewUpstream.Name, false, nil
		case source.CopyFrom != nil:
			var copied porchv1alpha2.PackageRevision
			err := r.Get(ctx, client.ObjectKey{Namespace: pr.Namespace, Name: source.CopyFrom.Name}, &copied)
			if apierrors.IsNotFound(err) {
				return "", false, nil
			}
			if err != nil {
				return "", false, pkgerrors.Wrapf(err, "failed to get copy source %q of package revision %q", source.CopyFrom.Name, pr.Name)
			}
			pr = &copied
		default:
			return "", false, nil
		}
	}
}

// validateCurrentUpstreamName checks that the old upstream is the named package revision.
func validateCurrentUpstreamName(oldUpstream *porchv1alpha2.PackageRevision, expectedName string) error {
	if oldUpstream.Name != expectedName {
		return fmt.Errorf("current upstream package revision %q, recorded in the Kptfile, does not match the actual (local) upstream package revision %q",
			oldUpstream.Name, expectedName)
	}
	return nil
}

// validateRecordedOrigin checks that the old upstream is where the local package
// records its upstream. A raw git clone (isRawGitClone) records a directory
// relative to the repository root; otherwise either that or a directory relative
// to the Repository's directory is accepted.
func (r *PackageRevisionReconciler) validateRecordedOrigin(ctx context.Context, oldUpstream *porchv1alpha2.PackageRevision, recorded packageGitOrigin, recordedDirectory string, isRawGitClone bool) error {
	oldOrigin, err := r.resolveRegisteredOrigin(ctx, oldUpstream)
	if err != nil {
		return err
	}

	rawErr := compareUpstreamOrigins(oldOrigin, asRawGitOrigin(recorded, recordedDirectory))
	if isRawGitClone || rawErr == nil {
		return rawErr
	}
	return compareUpstreamOrigins(oldOrigin, recorded)
}

// asRawGitOrigin returns recorded with directory as its package path.
func asRawGitOrigin(recorded packageGitOrigin, directory string) packageGitOrigin {
	recorded.pkgPath = strings.Trim(directory, "/")
	return recorded
}

// resolveRegisteredOrigin returns the git location of a registered package
// revision: the URL from its selfLock, the path from its Repository's directory
// and package name.
func (r *PackageRevisionReconciler) resolveRegisteredOrigin(ctx context.Context, pr *porchv1alpha2.PackageRevision) (packageGitOrigin, error) {
	blank := packageGitOrigin{}
	lock := pr.Status.SelfLock
	if lock == nil || lock.Git == nil {
		return blank, fmt.Errorf("current upstream package revision %q, recorded in the Kptfile, has no git location to compare with the actual (local) upstream",
			pr.Name)
	}
	if pr.Status.Revision < 1 {
		return blank, fmt.Errorf("current upstream package revision %q, recorded in the Kptfile, has no revision number", pr.Name)
	}

	var repo configapi.Repository
	if err := r.Get(ctx, client.ObjectKey{Namespace: pr.Namespace, Name: pr.Spec.RepositoryName}, &repo); err != nil {
		return blank, pkgerrors.Wrapf(err, "failed to get repository %q of current upstream package revision %q", pr.Spec.RepositoryName, pr.Name)
	}
	if repo.Spec.Git == nil {
		return blank, fmt.Errorf("repository %q of current upstream package revision %q is not a git repository", pr.Spec.RepositoryName, pr.Name)
	}

	return packageGitOrigin{
		repoURL:  strings.TrimSuffix(lock.Git.Repo, ".git"),
		pkgPath:  path.Join(strings.Trim(repo.Spec.Git.Directory, "/"), pr.Spec.PackageName),
		revision: pr.Status.Revision,
	}, nil
}

// compareUpstreamOrigins checks that the two origins are equal.
func compareUpstreamOrigins(oldOrigin, localOrigin packageGitOrigin) error {
	if oldOrigin.repoURL != localOrigin.repoURL {
		return fmt.Errorf("current upstream repository %q, recorded in the Kptfile, does not match the actual (local) upstream repository %q",
			oldOrigin.repoURL, localOrigin.repoURL)
	}
	if oldOrigin.pkgPath != localOrigin.pkgPath {
		return fmt.Errorf("current upstream package %q, recorded in the Kptfile, does not match the actual (local) upstream package %q",
			oldOrigin.pkgPath, localOrigin.pkgPath)
	}
	if oldOrigin.revision != localOrigin.revision {
		return fmt.Errorf("current upstream revision (v%d), recorded in the Kptfile, does not match the actual (local) upstream revision (v%d)",
			oldOrigin.revision, localOrigin.revision)
	}
	return nil
}

// resolveGitOriginFromLock returns the origin recorded by an upstream lock.
func resolveGitOriginFromLock(lock *porchv1alpha2.GitLock) (packageGitOrigin, error) {
	return resolveGitOriginFromKptfile(&kptfilev1.Git{Repo: lock.Repo, Directory: lock.Directory, Ref: lock.Ref})
}

// resolveGitOriginFromKptfile returns the origin recorded by a Kptfile upstream.
// Only refs managed by Porch ("<repository directory>/<package path>/vN") can be
// resolved.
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

// getCurrentUpstream returns the published package revision named by the Kptfile's
// upstream ref or, when it has no ref, the one whose self lock matches its git
// upstream: by locked commit, or by git ref when no commit is locked.
func (r *PackageRevisionReconciler) getCurrentUpstream(ctx context.Context, namespace, kptfile string) (*porchv1alpha2.PackageRevision, error) {
	kf, err := kptfileutil.DecodeKptfile(strings.NewReader(kptfile))
	if err != nil {
		return nil, pkgerrors.Wrap(err, "failed to read Kptfile")
	}
	if kf.Upstream == nil {
		return nil, errors.New("no upstream in Kptfile")
	}
	if kf.Upstream.Ref != nil && kf.Upstream.Ref.Name != "" {
		return r.getPublishedPackageRevision(ctx, namespace, kf.Upstream.Ref.Name)
	}
	git := kf.Upstream.Git
	if git == nil {
		return nil, errors.New("no ref or git source in Kptfile upstream")
	}
	var commit string
	if kf.UpstreamLock != nil && kf.UpstreamLock.Git != nil {
		commit = kf.UpstreamLock.Git.Commit
	}
	var prs porchv1alpha2.PackageRevisionList
	if err := r.List(ctx, &prs, client.InNamespace(namespace)); err != nil {
		return nil, pkgerrors.Wrap(err, "failed to list package revisions")
	}
	var sameCommit *porchv1alpha2.PackageRevision
	for i := range prs.Items {
		pr := &prs.Items[i]
		lock := pr.Status.SelfLock
		if !porchv1alpha2.LifecycleIsPublished(pr.Spec.Lifecycle) || lock == nil || lock.Git == nil {
			continue
		}
		if strings.TrimSuffix(lock.Git.Repo, ".git") != strings.TrimSuffix(git.Repo, ".git") || !isLockedDirectory(lock.Git, git.Directory) {
			continue
		}
		if commit == "" {
			if lock.Git.Ref == git.Ref {
				return pr, nil
			}
			continue
		}
		if lock.Git.Commit != commit {
			continue
		}
		// The main revision can be at the same commit as the tagged one.
		if path.Base(lock.Git.Ref) == path.Base(git.Ref) {
			return pr, nil
		}
		if sameCommit == nil {
			sameCommit = pr
		}
	}
	if sameCommit != nil {
		return sameCommit, nil
	}
	return nil, fmt.Errorf("no published package revision matches Kptfile upstream repo %q directory %q ref %q commit %q", git.Repo, git.Directory, git.Ref, commit)
}

// isLockedDirectory reports whether directory is the package directory of a self
// lock. A raw git clone records it relative to the repository root, a clone of a
// registered package relative to the Repository's directory.
func isLockedDirectory(lock *porchv1alpha2.GitLock, directory string) bool {
	if lock.Directory == directory {
		return true
	}
	return strings.HasSuffix(directory, "/"+lock.Directory) && lock.Ref == path.Join(directory, path.Base(lock.Ref))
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
