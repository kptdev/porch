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
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"

	kptfilev1 "github.com/kptdev/kpt/api/kptfile/v1"
	kptfileko "github.com/kptdev/kpt/api/kubeobject/kptfile"
	"github.com/kptdev/kpt/pkg/kptfile/kptfileutil"
	porchapi "github.com/kptdev/porch/api/porch"
	porchv1alpha2 "github.com/kptdev/porch/api/porch/v1alpha2"
	pkgerrors "github.com/pkg/errors"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/kustomize/kyaml/yaml"
)

// applySubpackageOperation executes the independent subpackage operation and returns the resulting resources.
// Returns nil, nil if no source operation to be applied (subpackage operation already executed).
func (r *PackageRevisionReconciler) applySubpackageOperation(ctx context.Context, pr *porchv1alpha2.PackageRevision) (subpackageResources map[string]string, err error) {
	_, operation, err := r.selectSubpackageOperation(pr)
	if err != nil {
		return nil, err
	}

	resources, err := operation(ctx, pr)
	return resources, err
}

func (r *PackageRevisionReconciler) selectSubpackageOperation(pr *porchv1alpha2.PackageRevision) (subpackageOperationType string, operation prResourceOperation, err error) {
	if r.shouldSkipSubpackageOperation(pr) {
		operation = noOp
		subpackageOperationType = "no-op"
		return
	}

	if validationErr := porchapi.IsValidSubpackageDir(pr.Spec.SubpackageOperation.SubpackageDir); validationErr != nil {
		err = pkgerrors.Wrapf(validationErr, "specified subpackage directory %q is invalid", pr.Spec.SubpackageOperation.SubpackageDir)
		return
	}

	switch {
	case pr.Spec.SubpackageOperation.CloneFrom != nil:
		operation = r.clonePackage
		subpackageOperationType = "subpackage clone"
		return
	case pr.Spec.SubpackageOperation.Upgrade != nil:
		operation = r.upgradePackage
		subpackageOperationType = "subpackage upgrade"
		return
	default:
		err = pkgerrors.Errorf("subpackageOperation has no fields set")
		return
	}
}

// upsertSubpackageResourcesInDraft updates the resources of the package revision draft with a clone or an upgrade of an independent subpackage.
func (r *PackageRevisionReconciler) upsertSubpackageResourcesInDraftResources(ctx context.Context, pr *porchv1alpha2.PackageRevision, parentResources, subpackageResources map[string]string) (map[string]string, error) {
	if r.shouldSkipSubpackageOperation(pr) {
		return parentResources, nil
	}

	switch {
	case pr.Spec.SubpackageOperation.CloneFrom != nil:
		return r.insertSubpackageResourcesInDraftResources(ctx, pr, parentResources, subpackageResources)
	case pr.Spec.SubpackageOperation.Upgrade != nil:
		return r.upgradeSubpackageResourcesInDraftResources(ctx, pr, parentResources, subpackageResources)
	default:
		return nil, pkgerrors.Errorf("subpackageOperation has no fields set")
	}
}

// insertSubpackageResourcesInDraftResources adds the resources of the independent subpackage to the parent package revision
// at `SubpackageDir`
func (r *PackageRevisionReconciler) insertSubpackageResourcesInDraftResources(ctx context.Context, pr *porchv1alpha2.PackageRevision, parentResources, subpackageResources map[string]string) (map[string]string, error) {
	subpackageDir := pr.Spec.SubpackageOperation.SubpackageDir

	logger := log.FromContext(ctx)
	logger.V(1).Info("cloning subpackage resources into parent at ", "subpackageDir", subpackageDir)

	for resourceKey := range parentResources {
		if parentSubpackageDir := r.parentSubpackageFound(subpackageDir, resourceKey); parentSubpackageDir != "" {
			return nil, fmt.Errorf("cannot clone subpackage into another subpackage, parent already has a subpackage at %q (requested subpackageDir: %q)", parentSubpackageDir, subpackageDir)
		}

		if resourceKey == subpackageDir || strings.HasPrefix(resourceKey, subpackageDir+"/") {
			return nil, fmt.Errorf("cannot clone subpackage into parent, parent already has content at %q", subpackageDir)
		}
	}

	for subpackageResourceKey, subpackageResourceValue := range subpackageResources {
		parentResources[subpackageDir+"/"+subpackageResourceKey] = subpackageResourceValue
	}

	// Clear the status field from the cloned subpackage's Kptfile, matching v1alpha1 behaviour.
	subpkgKptfileKey := subpackageDir + "/" + kptfilev1.KptFileName
	if kf, err := kptfileko.NewFromPackage(map[string]string{
		kptfilev1.KptFileName: parentResources[subpkgKptfileKey],
	}); err == nil {
		if err := kf.ClearStatus(); err == nil {
			tmp := map[string]string{kptfilev1.KptFileName: ""}
			if err := kf.WriteToPackage(tmp); err == nil {
				parentResources[subpkgKptfileKey] = tmp[kptfilev1.KptFileName]
			}
		}
	}

	logger.V(1).Info("cloned subpackage resources into parent at ", "subpackageDir", subpackageDir)
	return parentResources, nil
}

// upgradeSubpackageResourcesInDraftResources updates the resources of the independent subpackage in the parent package revision
// at `SubpackageDir`
func (r *PackageRevisionReconciler) upgradeSubpackageResourcesInDraftResources(ctx context.Context, pr *porchv1alpha2.PackageRevision, parentResources, subpackageResources map[string]string) (map[string]string, error) {
	subpackageDir := pr.Spec.SubpackageOperation.SubpackageDir

	logger := log.FromContext(ctx)
	logger.V(1).Info("upgrading subpackage resources in parent at ", "subpackageDir", subpackageDir)

	subpackageFound := false
	for resourceKey := range parentResources {
		if resourceKey == subpackageDir {
			return nil, fmt.Errorf("cannot upgrade subpackage in parent, parent already has content at %q", subpackageDir)
		}

		if strings.HasPrefix(resourceKey, subpackageDir+"/") {
			subpackageFound = true
			delete(parentResources, resourceKey)
			continue
		}

		if parentSubpackageDir := r.parentSubpackageFound(subpackageDir, resourceKey); parentSubpackageDir != "" {
			return nil, fmt.Errorf("cannot upgrade subpackage in another subpackage, parent already has a subpackage at %q (requested subpackageDir: %q)", parentSubpackageDir, subpackageDir)
		}

	}

	if !subpackageFound {
		return nil, fmt.Errorf("cannot find subpackage in parent, parent does not have a subpackage at %q", subpackageDir)
	}

	for subpackageResourceKey, subpackageResourceValue := range subpackageResources {
		parentResources[subpackageDir+"/"+subpackageResourceKey] = subpackageResourceValue
	}

	logger.V(1).Info("upgraded subpackage resources in parent at ", "subpackageDir", subpackageDir)
	return parentResources, nil
}

// shouldSkipSubpackageOperation checks if the subpackage operation should be skipped
// Returns true if no operation is specified or if the operation has already been executed
func (r *PackageRevisionReconciler) shouldSkipSubpackageOperation(pr *porchv1alpha2.PackageRevision) bool {
	if pr.Spec.SubpackageOperation == nil {
		return true
	}

	subpackageOperationHash := r.getSubpackageOperationHash(pr)

	if subpackageOperationHash == "" {
		return false
	}

	if subpackageOperationHash == pr.Status.LastSubpackageOperationHash {
		return true
	}

	return false
}

// getSubpackageOperationHash returns a hash of spec.subpackageOperation for idempotency.
// The hash covers the spec struct as stored in the CR — it does not resolve upstream
// content. If upstreamRef points to a draft PackageRevision whose content is mutated
// without changing its name, the hash is unchanged and the operation is skipped.
// To force re-execution, change any field in spec.subpackageOperation (e.g. point
// upstreamRef at a new revision).
func (r *PackageRevisionReconciler) getSubpackageOperationHash(pr *porchv1alpha2.PackageRevision) string {
	if pr.Spec.SubpackageOperation == nil {
		return pr.Status.LastSubpackageOperationHash
	}

	subpackageOperationBytes, err := yaml.Marshal(pr.Spec.SubpackageOperation)
	if err != nil {
		return ""
	}

	subpackageOperationHash := sha256.Sum256(subpackageOperationBytes)
	return "sha256:" + hex.EncodeToString(subpackageOperationHash[:])
}

func (r *PackageRevisionReconciler) parentSubpackageFound(subpackageDir, resourceKey string) string {
	if strings.HasSuffix(resourceKey, kptfilev1.KptFileName) {
		resourceKey = strings.TrimSuffix(resourceKey, "/"+kptfilev1.KptFileName)
	} else {
		return ""
	}

	if subpackageDir == resourceKey || strings.HasPrefix(subpackageDir, resourceKey+"/") {
		return resourceKey
	}

	return ""
}

// MaxSubpackageUpstreams caps recorded subpackage upstreams per PackageRevision. Beyond it the
// list is truncated and fails closed.
const MaxSubpackageUpstreams = 100

// subpackageUpstreamsFromResources returns the upstreams of independent subpackages, sorted by path.
// A Kptfile that fails to decode is reported in unparsed, and its previous entry is kept, so a bad
// edit cannot make its upstream deletable.
func subpackageUpstreamsFromResources(resources map[string]string, previous []porchv1alpha2.SubpackageUpstream) (
	upstreams []porchv1alpha2.SubpackageUpstream, truncated bool, unparsed []string) {
	// scan each Kptfile below a subdirectory and record its upstream.
	for key, content := range resources {
		// Skip the root Kptfile and any file that is not a Kptfile.
		dir, ok := strings.CutSuffix(key, "/"+kptfilev1.KptFileName)
		if !ok || dir == "" {
			continue
		}

		// An undecodable Kptfile is reported, not dropped. Its previous entry is carried over below.
		kf, err := kptfileutil.DecodeKptfile(strings.NewReader(content))
		if err != nil {
			unparsed = append(unparsed, dir)
			continue
		}
		// Without an upstream lock, the subpackage is local and is not an upstream.
		if kf.UpstreamLock == nil || kf.UpstreamLock.Git == nil {
			continue
		}

		entry := porchv1alpha2.SubpackageUpstream{
			Path:    dir,
			Locator: porchv1alpha2.KptLocatorToLocator(*kf.UpstreamLock),
		}
		// The name identifies an in-cluster upstream. The locator is used for external ones.
		if kf.Upstream != nil && kf.Upstream.Ref != nil {
			entry.Name = kf.Upstream.Ref.Name
		}
		upstreams = append(upstreams, entry)
	}

	// keep the previous entry for each unparsed subpackage.
	upstreams = append(upstreams, carryUnparsedUpstreams(previous, upstreams, unparsed)...)

	// sort by path, so the cap below always drops the same entries.
	sort.Slice(upstreams, func(i, j int) bool { return upstreams[i].Path < upstreams[j].Path })
	sort.Strings(unparsed)

	// cap last, after carry-over and sorting, so the cut is deterministic.
	if len(upstreams) > MaxSubpackageUpstreams {
		upstreams = upstreams[:MaxSubpackageUpstreams]
		truncated = true
	}
	return upstreams, truncated, unparsed
}

// carryUnparsedUpstreams returns previous entries for unparsed paths with no parsed entry.
func carryUnparsedUpstreams(previous, parsed []porchv1alpha2.SubpackageUpstream, unparsed []string) []porchv1alpha2.SubpackageUpstream {
	if len(unparsed) == 0 {
		return nil
	}
	pending := make(map[string]bool, len(unparsed))
	for _, dir := range unparsed {
		pending[dir] = true
	}
	for _, up := range parsed {
		delete(pending, up.Path)
	}

	var carried []porchv1alpha2.SubpackageUpstream
	for _, up := range previous {
		if pending[up.Path] {
			carried = append(carried, up)
		}
	}
	return carried
}
