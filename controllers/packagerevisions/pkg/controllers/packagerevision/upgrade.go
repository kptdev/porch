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
	"strings"

	kptfilev1 "github.com/kptdev/kpt/api/kptfile/v1"
	"github.com/kptdev/kpt/pkg/kptfile/kptfileutil"
	"github.com/kptdev/kpt/pkg/lib/kptops"
	porchapi "github.com/kptdev/porch/api/porch"
	porchv1alpha2 "github.com/kptdev/porch/api/porch/v1alpha2"
	"github.com/kptdev/porch/pkg/repository"
	pkgerrors "github.com/pkg/errors"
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

	currentPR, err := r.getPackageRevisionForUpgrade(ctx, pr)
	if err != nil {
		return nil, pkgerrors.Wrapf(err, "current package")
	}
	// Pass the subpackage dir from the operation being reconciled (pr), not from
	// currentPR. Completed subpackage operations remain in spec, so if currentPR
	// itself had a SubpackageOperation, using currentPR's spec would incorrectly
	// extract only that subpackage's resources for a subsequent whole-package upgrade.
	currentResources, err := r.getPackageResourcesForUpgrade(ctx, currentPR, upgradeSubpackageDir(pr))
	if err != nil {
		return nil, pkgerrors.Wrapf(err, "failed to read package resources for upgrade")
	}
	oldUpstreamPR, err := r.getOldUpstream(ctx, pr.Namespace, currentResources[kptfilev1.KptFileName])
	if err != nil {
		return nil, pkgerrors.Wrapf(err, "old upstream")
	}
	newUpstreamPR, err := r.getPublishedPackageRevision(ctx, pr.Namespace, upgrade.NewUpstream.Name)
	if err != nil {
		return nil, pkgerrors.Wrapf(err, "new upstream")
	}
	if err := validateUpgradeUpstreams(upgrade, oldUpstreamPR, newUpstreamPR); err != nil {
		return nil, pkgerrors.Wrapf(err, "invalid upstream package reference")
	}

	log := log.FromContext(ctx)
	log.V(1).Info("upgrading package", "oldUpstream", oldUpstreamPR.Name,
		"newUpstream", newUpstreamPR.Name, "current", currentPR.Name)

	oldUpstreamResources, err := r.getPackageResources(ctx, oldUpstreamPR)
	if err != nil {
		return nil, pkgerrors.Wrapf(err, "failed to read old upstream resources")
	}
	newUpstreamContent, newUpstreamResources, err := r.getPackageContentAndResources(ctx, newUpstreamPR)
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
		repository.PackageResources{Contents: oldUpstreamResources},
		repository.PackageResources{Contents: newUpstreamResources},
		strategy,
	)
	if err != nil {
		return nil, pkgerrors.Wrapf(err, "3-way merge failed")
	}

	// Update Kptfile upstream/upstreamLock to point at new upstream.
	newUpstream, newUpstreamLock, err := newUpstreamContent.GetLock(ctx)
	if err != nil {
		return nil, pkgerrors.Wrapf(err, "failed to get new upstream lock")
	}
	// GetLock does not set Ref; carry the new upstream PR name forward so the
	// rehome-safe reference survives upgrades, not just the initial clone.
	newUpstream.Ref = &kptfilev1.UpstreamRef{Name: newUpstreamPR.Name}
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

// validateUpgradeUpstreams checks that the old and new upstream references in
// an upgrade request point at revisions of the same package. ForceUpgrade
// skips the check.
func validateUpgradeUpstreams(upgrade *porchv1alpha2.PackageUpgradeSpec, oldUpstream, newUpstream *porchv1alpha2.PackageRevision) error {
	if upgrade.ForceUpgrade {
		return nil
	}
	if oldUpstream.Spec.RepositoryName != newUpstream.Spec.RepositoryName ||
		oldUpstream.Spec.PackageName != newUpstream.Spec.PackageName {
		return fmt.Errorf("new upstream %q (package %q in repository %q) is not a revision of the same package as old upstream %q (package %q in repository %q)",
			newUpstream.Name, newUpstream.Spec.PackageName, newUpstream.Spec.RepositoryName,
			oldUpstream.Name, oldUpstream.Spec.PackageName, oldUpstream.Spec.RepositoryName)
	}
	return nil
}

// getOldUpstream returns the published package revision named by the Kptfile's
// upstream ref or, when it has no ref, the one whose self lock matches its git upstream
// lock commit, falling back to the git upstream ref when no commit is locked.
func (r *PackageRevisionReconciler) getOldUpstream(ctx context.Context, namespace, kptfile string) (*porchv1alpha2.PackageRevision, error) {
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
	for i := range prs.Items {
		pr := &prs.Items[i]
		lock := pr.Status.SelfLock
		if !porchv1alpha2.LifecycleIsPublished(pr.Spec.Lifecycle) || lock == nil || lock.Git == nil {
			continue
		}
		if strings.TrimSuffix(lock.Git.Repo, ".git") != strings.TrimSuffix(git.Repo, ".git") || lock.Git.Directory != git.Directory {
			continue
		}
		if (commit != "" && lock.Git.Commit == commit) || (commit == "" && lock.Git.Ref == git.Ref) {
			return pr, nil
		}
	}
	return nil, fmt.Errorf("no published package revision matches Kptfile upstream repo %q directory %q ref %q commit %q", git.Repo, git.Directory, git.Ref, commit)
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
