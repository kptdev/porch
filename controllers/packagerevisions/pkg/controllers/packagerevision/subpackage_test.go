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
	"strings"
	"testing"
	"time"

	kptfilev1 "github.com/kptdev/kpt/api/kptfile/v1"
	"github.com/kptdev/porch/api/porch/key"
	porchv1alpha2 "github.com/kptdev/porch/api/porch/v1alpha2"
	configtypes "github.com/kptdev/porch/config/types"
	mockclient "github.com/kptdev/porch/test/mockery/mocks/external/sigs.k8s.io/controller-runtime/pkg/client"
	mockrepository "github.com/kptdev/porch/test/mockery/mocks/porch/pkg/repository"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestShouldSkipSubpackageOperationNilOperation(t *testing.T) {
	r := &PackageRevisionReconciler{}
	pr := &porchv1alpha2.PackageRevision{}

	assert.True(t, r.shouldSkipSubpackageOperation(pr))
}

func TestShouldSkipSubpackageOperationNewOperation(t *testing.T) {
	r := &PackageRevisionReconciler{}
	pr := &porchv1alpha2.PackageRevision{
		Spec: porchv1alpha2.PackageRevisionSpec{
			SubpackageOperation: &porchv1alpha2.SubpackageOperation{
				SubpackageDir: "my-subpkg",
				CloneFrom: &porchv1alpha2.UpstreamPackage{
					UpstreamRef: &porchv1alpha2.PackageRevisionRef{Name: "upstream.pkg.v1"},
				},
			},
		},
	}

	assert.False(t, r.shouldSkipSubpackageOperation(pr))
}

func TestShouldSkipSubpackageOperationAlreadyExecuted(t *testing.T) {
	r := &PackageRevisionReconciler{}
	pr := &porchv1alpha2.PackageRevision{
		Spec: porchv1alpha2.PackageRevisionSpec{
			SubpackageOperation: &porchv1alpha2.SubpackageOperation{
				SubpackageDir: "my-subpkg",
				CloneFrom: &porchv1alpha2.UpstreamPackage{
					UpstreamRef: &porchv1alpha2.PackageRevisionRef{Name: "upstream.pkg.v1"},
				},
			},
		},
	}
	pr.Status.LastSubpackageOperationHash = r.getSubpackageOperationHash(pr)

	assert.True(t, r.shouldSkipSubpackageOperation(pr))
}

func TestShouldSkipSubpackageOperationDifferentHash(t *testing.T) {
	r := &PackageRevisionReconciler{}
	pr := &porchv1alpha2.PackageRevision{
		Spec: porchv1alpha2.PackageRevisionSpec{
			SubpackageOperation: &porchv1alpha2.SubpackageOperation{
				SubpackageDir: "my-subpkg",
				CloneFrom: &porchv1alpha2.UpstreamPackage{
					UpstreamRef: &porchv1alpha2.PackageRevisionRef{Name: "upstream.pkg.v1"},
				},
			},
		},
		Status: porchv1alpha2.PackageRevisionStatus{
			LastSubpackageOperationHash: "sha256:stale-hash",
		},
	}

	assert.False(t, r.shouldSkipSubpackageOperation(pr))
}

func TestGetSubpackageOperationHashDeterministic(t *testing.T) {
	r := &PackageRevisionReconciler{}
	pr := &porchv1alpha2.PackageRevision{
		Spec: porchv1alpha2.PackageRevisionSpec{
			SubpackageOperation: &porchv1alpha2.SubpackageOperation{
				SubpackageDir: "my-subpkg",
				CloneFrom: &porchv1alpha2.UpstreamPackage{
					UpstreamRef: &porchv1alpha2.PackageRevisionRef{Name: "upstream.pkg.v1"},
				},
			},
		},
	}

	hash1 := r.getSubpackageOperationHash(pr)
	hash2 := r.getSubpackageOperationHash(pr)
	assert.Equal(t, hash1, hash2)
	assert.Contains(t, hash1, "sha256:")
}

func TestGetSubpackageOperationHashNilOperation(t *testing.T) {
	r := &PackageRevisionReconciler{}
	pr := &porchv1alpha2.PackageRevision{
		Status: porchv1alpha2.PackageRevisionStatus{
			LastSubpackageOperationHash: "sha256:previous-hash",
		},
	}

	hash := r.getSubpackageOperationHash(pr)
	assert.Equal(t, "sha256:previous-hash", hash)
}

func TestGetSubpackageOperationHashDifferentForDifferentOps(t *testing.T) {
	r := &PackageRevisionReconciler{}
	pr1 := &porchv1alpha2.PackageRevision{
		Spec: porchv1alpha2.PackageRevisionSpec{
			SubpackageOperation: &porchv1alpha2.SubpackageOperation{
				SubpackageDir: "subpkg-a",
				CloneFrom: &porchv1alpha2.UpstreamPackage{
					UpstreamRef: &porchv1alpha2.PackageRevisionRef{Name: "upstream.pkg.v1"},
				},
			},
		},
	}
	pr2 := &porchv1alpha2.PackageRevision{
		Spec: porchv1alpha2.PackageRevisionSpec{
			SubpackageOperation: &porchv1alpha2.SubpackageOperation{
				SubpackageDir: "subpkg-b",
				CloneFrom: &porchv1alpha2.UpstreamPackage{
					UpstreamRef: &porchv1alpha2.PackageRevisionRef{Name: "upstream.pkg.v1"},
				},
			},
		},
	}

	assert.NotEqual(t, r.getSubpackageOperationHash(pr1), r.getSubpackageOperationHash(pr2))
}

const minimalKptfile = `apiVersion: kpt.dev/v1
kind: Kptfile
metadata:
  name: my-subpkg
info:
  description: test
status:
  conditions:
  - type: Ready
    status: "True"
`

func TestInsertSubpackageResourcesSuccess(t *testing.T) {
	r := &PackageRevisionReconciler{}
	pr := &porchv1alpha2.PackageRevision{
		Spec: porchv1alpha2.PackageRevisionSpec{
			SubpackageOperation: &porchv1alpha2.SubpackageOperation{
				SubpackageDir: "my-subpkg",
				CloneFrom:     &porchv1alpha2.UpstreamPackage{},
			},
		},
	}

	parentResources := map[string]string{
		"Kptfile":     "parent-kptfile",
		"parent.yaml": "parent-content",
	}
	subpkgResources := map[string]string{
		"Kptfile":       minimalKptfile,
		"resource.yaml": "subpkg-resource",
	}

	result, err := r.insertSubpackageResourcesInDraftResources(context.Background(), pr, parentResources, subpkgResources)
	require.NoError(t, err)
	assert.Equal(t, "parent-kptfile", result["Kptfile"])
	assert.Equal(t, "parent-content", result["parent.yaml"])
	assert.Equal(t, "subpkg-resource", result["my-subpkg/resource.yaml"])
	// Status should be cleared from the cloned subpackage Kptfile.
	assert.NotContains(t, result["my-subpkg/Kptfile"], "status:")
	assert.Contains(t, result["my-subpkg/Kptfile"], "name: my-subpkg")
}

func TestInsertSubpackageResourcesConflictExactPath(t *testing.T) {
	r := &PackageRevisionReconciler{}
	pr := &porchv1alpha2.PackageRevision{
		Spec: porchv1alpha2.PackageRevisionSpec{
			SubpackageOperation: &porchv1alpha2.SubpackageOperation{
				SubpackageDir: "my-subpkg",
				CloneFrom:     &porchv1alpha2.UpstreamPackage{},
			},
		},
	}

	parentResources := map[string]string{
		"Kptfile":   "parent-kptfile",
		"my-subpkg": "a file at exactly the subpackage dir path",
	}
	subpkgResources := map[string]string{"Kptfile": "subpkg-kptfile"}

	_, err := r.insertSubpackageResourcesInDraftResources(context.Background(), pr, parentResources, subpkgResources)
	assert.ErrorContains(t, err, "cannot clone subpackage into parent")
	assert.ErrorContains(t, err, "my-subpkg")
}

func TestInsertSubpackageResourcesConflict(t *testing.T) {
	r := &PackageRevisionReconciler{}
	pr := &porchv1alpha2.PackageRevision{
		Spec: porchv1alpha2.PackageRevisionSpec{
			SubpackageOperation: &porchv1alpha2.SubpackageOperation{
				SubpackageDir: "my-subpkg",
				CloneFrom:     &porchv1alpha2.UpstreamPackage{},
			},
		},
	}

	parentResources := map[string]string{
		"Kptfile":                 "parent-kptfile",
		"my-subpkg/existing.yaml": "existing",
	}
	subpkgResources := map[string]string{
		"Kptfile": "subpkg-kptfile",
	}

	_, err := r.insertSubpackageResourcesInDraftResources(context.Background(), pr, parentResources, subpkgResources)
	assert.ErrorContains(t, err, "cannot clone subpackage into parent")
	assert.ErrorContains(t, err, "my-subpkg")
}

func TestInsertSubpackageResourcesEmptySubpackage(t *testing.T) {
	r := &PackageRevisionReconciler{}
	pr := &porchv1alpha2.PackageRevision{
		Spec: porchv1alpha2.PackageRevisionSpec{
			SubpackageOperation: &porchv1alpha2.SubpackageOperation{
				SubpackageDir: "my-subpkg",
				CloneFrom:     &porchv1alpha2.UpstreamPackage{},
			},
		},
	}

	parentResources := map[string]string{"Kptfile": "parent"}
	result, err := r.insertSubpackageResourcesInDraftResources(context.Background(), pr, parentResources, map[string]string{})
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"Kptfile": "parent"}, result)
}

func TestUpgradeSubpackageResourcesSuccess(t *testing.T) {
	r := &PackageRevisionReconciler{}
	pr := &porchv1alpha2.PackageRevision{
		Spec: porchv1alpha2.PackageRevisionSpec{
			SubpackageOperation: &porchv1alpha2.SubpackageOperation{
				SubpackageDir: "my-subpkg",
				Upgrade:       &porchv1alpha2.PackageUpgradeSpec{},
			},
		},
	}

	parentResources := map[string]string{
		"Kptfile":            "parent-kptfile",
		"parent.yaml":        "parent-content",
		"my-subpkg/Kptfile":  "old-subpkg-kptfile",
		"my-subpkg/old.yaml": "old-content",
	}
	newSubpkgResources := map[string]string{
		"Kptfile":  "new-subpkg-kptfile",
		"new.yaml": "new-content",
	}

	result, err := r.upgradeSubpackageResourcesInDraftResources(context.Background(), pr, parentResources, newSubpkgResources)
	require.NoError(t, err)
	assert.Equal(t, "parent-kptfile", result["Kptfile"])
	assert.Equal(t, "parent-content", result["parent.yaml"])
	assert.Equal(t, "new-subpkg-kptfile", result["my-subpkg/Kptfile"])
	assert.Equal(t, "new-content", result["my-subpkg/new.yaml"])
	assert.NotContains(t, result, "my-subpkg/old.yaml")
}

func TestUpgradeSubpackageResourcesNotFound(t *testing.T) {
	r := &PackageRevisionReconciler{}
	pr := &porchv1alpha2.PackageRevision{
		Spec: porchv1alpha2.PackageRevisionSpec{
			SubpackageOperation: &porchv1alpha2.SubpackageOperation{
				SubpackageDir: "nonexistent",
				Upgrade:       &porchv1alpha2.PackageUpgradeSpec{},
			},
		},
	}

	parentResources := map[string]string{
		"Kptfile":     "parent-kptfile",
		"parent.yaml": "parent-content",
	}

	_, err := r.upgradeSubpackageResourcesInDraftResources(context.Background(), pr, parentResources, map[string]string{"Kptfile": "new"})
	assert.ErrorContains(t, err, "does not have a subpackage at")
}

func TestUpsertSubpackageResourcesClonePath(t *testing.T) {
	r := &PackageRevisionReconciler{}
	pr := &porchv1alpha2.PackageRevision{
		Spec: porchv1alpha2.PackageRevisionSpec{
			SubpackageOperation: &porchv1alpha2.SubpackageOperation{
				SubpackageDir: "subpkg",
				CloneFrom: &porchv1alpha2.UpstreamPackage{
					UpstreamRef: &porchv1alpha2.PackageRevisionRef{Name: "upstream.pkg.v1"},
				},
			},
		},
	}

	parentResources := map[string]string{"Kptfile": "parent"}
	subpkgResources := map[string]string{"Kptfile": "subpkg"}

	result, err := r.upsertSubpackageResourcesInDraftResources(context.Background(), pr, parentResources, subpkgResources)
	require.NoError(t, err)
	assert.Contains(t, result, "subpkg/Kptfile")
}

func TestUpsertSubpackageResourcesUpgradePath(t *testing.T) {
	r := &PackageRevisionReconciler{}
	pr := &porchv1alpha2.PackageRevision{
		Spec: porchv1alpha2.PackageRevisionSpec{
			SubpackageOperation: &porchv1alpha2.SubpackageOperation{
				SubpackageDir: "subpkg",
				Upgrade:       &porchv1alpha2.PackageUpgradeSpec{},
			},
		},
	}

	parentResources := map[string]string{
		"Kptfile":         "parent",
		"subpkg/Kptfile":  "old",
		"subpkg/old.yaml": "old",
	}
	subpkgResources := map[string]string{"Kptfile": "new"}

	result, err := r.upsertSubpackageResourcesInDraftResources(context.Background(), pr, parentResources, subpkgResources)
	require.NoError(t, err)
	assert.Equal(t, "new", result["subpkg/Kptfile"])
	assert.NotContains(t, result, "subpkg/old.yaml")
}

func TestUpsertSubpackageResourcesNoFieldsSet(t *testing.T) {
	r := &PackageRevisionReconciler{}
	pr := &porchv1alpha2.PackageRevision{
		Spec: porchv1alpha2.PackageRevisionSpec{
			SubpackageOperation: &porchv1alpha2.SubpackageOperation{
				SubpackageDir: "subpkg",
			},
		},
	}

	_, err := r.upsertSubpackageResourcesInDraftResources(context.Background(), pr, map[string]string{}, map[string]string{})
	assert.ErrorContains(t, err, "no fields set")
}

func TestUpsertSubpackageResourcesSkippedWhenNil(t *testing.T) {
	r := &PackageRevisionReconciler{}
	pr := &porchv1alpha2.PackageRevision{}

	parentResources := map[string]string{"Kptfile": "parent"}
	result, err := r.upsertSubpackageResourcesInDraftResources(context.Background(), pr, parentResources, map[string]string{})
	require.NoError(t, err)
	assert.Equal(t, parentResources, result)
}

// --- Tests for parentSubpackageFound ---

func TestParentSubpackageFoundExactMatch(t *testing.T) {
	r := &PackageRevisionReconciler{}
	assert.Equal(t, "sub", r.parentSubpackageFound("sub", "sub/Kptfile"))
}

func TestParentSubpackageFoundParentOfTarget(t *testing.T) {
	r := &PackageRevisionReconciler{}
	assert.Equal(t, "sub", r.parentSubpackageFound("sub/nested", "sub/Kptfile"))
}

func TestParentSubpackageFoundDeeplyNested(t *testing.T) {
	r := &PackageRevisionReconciler{}
	assert.Equal(t, "a/b", r.parentSubpackageFound("a/b/c/d", "a/b/Kptfile"))
}

func TestParentSubpackageFoundNoMatchNonKptfile(t *testing.T) {
	r := &PackageRevisionReconciler{}
	assert.Equal(t, "", r.parentSubpackageFound("sub", "sub/resource.yaml"))
}

func TestParentSubpackageFoundNoMatchUnrelatedDir(t *testing.T) {
	r := &PackageRevisionReconciler{}
	assert.Equal(t, "", r.parentSubpackageFound("sub/nested", "other/Kptfile"))
}

func TestParentSubpackageFoundNoMatchSibling(t *testing.T) {
	r := &PackageRevisionReconciler{}
	assert.Equal(t, "", r.parentSubpackageFound("sub/nested", "sub/other/Kptfile"))
}

func TestParentSubpackageFoundNoMatchDeeper(t *testing.T) {
	r := &PackageRevisionReconciler{}
	assert.Equal(t, "", r.parentSubpackageFound("sub", "sub/nested/Kptfile"))
}

func TestParentSubpackageFoundNoMatchRootKptfile(t *testing.T) {
	r := &PackageRevisionReconciler{}
	assert.Equal(t, "", r.parentSubpackageFound("sub", "Kptfile"))
}

func TestParentSubpackageFoundNoMatchSimilarPrefix(t *testing.T) {
	r := &PackageRevisionReconciler{}
	assert.Equal(t, "", r.parentSubpackageFound("subpkg", "sub/Kptfile"))
}

// --- Tests for insert with parentSubpackageFound detection ---

func TestInsertSubpackageResourcesConflictWithParentSubpackage(t *testing.T) {
	r := &PackageRevisionReconciler{}
	pr := &porchv1alpha2.PackageRevision{
		Spec: porchv1alpha2.PackageRevisionSpec{
			SubpackageOperation: &porchv1alpha2.SubpackageOperation{
				SubpackageDir: "sub/nested",
				CloneFrom:     &porchv1alpha2.UpstreamPackage{},
			},
		},
	}

	parentResources := map[string]string{
		"Kptfile":     "parent-kptfile",
		"sub/Kptfile": "existing subpackage kptfile",
	}
	subpkgResources := map[string]string{"Kptfile": "new-subpkg"}

	_, err := r.insertSubpackageResourcesInDraftResources(context.Background(), pr, parentResources, subpkgResources)
	assert.ErrorContains(t, err, "cannot clone subpackage into another subpackage")
	assert.ErrorContains(t, err, "sub")
}

func TestInsertSubpackageResourcesNoConflictWithDeeperKptfile(t *testing.T) {
	// A Kptfile deeper than the target subpackageDir should NOT conflict
	r := &PackageRevisionReconciler{}
	pr := &porchv1alpha2.PackageRevision{
		Spec: porchv1alpha2.PackageRevisionSpec{
			SubpackageOperation: &porchv1alpha2.SubpackageOperation{
				SubpackageDir: "sub",
				CloneFrom:     &porchv1alpha2.UpstreamPackage{},
			},
		},
	}

	parentResources := map[string]string{
		"Kptfile":       "parent-kptfile",
		"other/Kptfile": "sibling subpackage",
	}
	subpkgResources := map[string]string{"Kptfile": "new-subpkg"}

	result, err := r.insertSubpackageResourcesInDraftResources(context.Background(), pr, parentResources, subpkgResources)
	require.NoError(t, err)
	assert.Contains(t, result, "sub/Kptfile")
}

// --- Tests for upgrade with new conflict detection ---

func TestUpgradeSubpackageResourcesExactMatchContent(t *testing.T) {
	r := &PackageRevisionReconciler{}
	pr := &porchv1alpha2.PackageRevision{
		Spec: porchv1alpha2.PackageRevisionSpec{
			SubpackageOperation: &porchv1alpha2.SubpackageOperation{
				SubpackageDir: "my-subpkg",
				Upgrade:       &porchv1alpha2.PackageUpgradeSpec{},
			},
		},
	}

	// Parent has a file named exactly "my-subpkg" (not a directory prefix)
	parentResources := map[string]string{
		"Kptfile":   "parent-kptfile",
		"my-subpkg": "some file exactly at the subpackage dir path",
	}

	_, err := r.upgradeSubpackageResourcesInDraftResources(context.Background(), pr, parentResources, map[string]string{"Kptfile": "new"})
	assert.ErrorContains(t, err, "cannot upgrade subpackage in parent, parent already has content at")
}

func TestUpgradeSubpackageResourcesConflictWithParentSubpackage(t *testing.T) {
	r := &PackageRevisionReconciler{}
	pr := &porchv1alpha2.PackageRevision{
		Spec: porchv1alpha2.PackageRevisionSpec{
			SubpackageOperation: &porchv1alpha2.SubpackageOperation{
				SubpackageDir: "sub/nested/target",
				Upgrade:       &porchv1alpha2.PackageUpgradeSpec{},
			},
		},
	}

	parentResources := map[string]string{
		"Kptfile":     "parent-kptfile",
		"sub/Kptfile": "parent subpackage kptfile",
	}

	_, err := r.upgradeSubpackageResourcesInDraftResources(context.Background(), pr, parentResources, map[string]string{"Kptfile": "new"})
	assert.ErrorContains(t, err, "cannot upgrade subpackage in another subpackage")
	assert.ErrorContains(t, err, "sub")
}

func TestUpgradeSubpackageResourcesUpdatedErrorMessage(t *testing.T) {
	// Verify the updated error message uses "cannot find subpackage"
	r := &PackageRevisionReconciler{}
	pr := &porchv1alpha2.PackageRevision{
		Spec: porchv1alpha2.PackageRevisionSpec{
			SubpackageOperation: &porchv1alpha2.SubpackageOperation{
				SubpackageDir: "nonexistent",
				Upgrade:       &porchv1alpha2.PackageUpgradeSpec{},
			},
		},
	}

	parentResources := map[string]string{"Kptfile": "parent"}
	_, err := r.upgradeSubpackageResourcesInDraftResources(context.Background(), pr, parentResources, map[string]string{"Kptfile": "new"})
	assert.ErrorContains(t, err, "cannot find subpackage in parent")
	assert.ErrorContains(t, err, "nonexistent")
}

// --- Tests for selectSubpackageOperation validation ---

func TestSelectSubpackageOperationInvalidDir(t *testing.T) {
	r := &PackageRevisionReconciler{}
	pr := &porchv1alpha2.PackageRevision{
		Spec: porchv1alpha2.PackageRevisionSpec{
			SubpackageOperation: &porchv1alpha2.SubpackageOperation{
				SubpackageDir: "/absolute-path",
				CloneFrom: &porchv1alpha2.UpstreamPackage{
					UpstreamRef: &porchv1alpha2.PackageRevisionRef{Name: "upstream.pkg.v1"},
				},
			},
		},
		Status: porchv1alpha2.PackageRevisionStatus{CreationSource: "init"},
	}

	opType, _, err := r.selectSubpackageOperation(pr)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "invalid")
	assert.Empty(t, opType)
}

func TestSelectSubpackageOperationInvalidDirDoubleDots(t *testing.T) {
	r := &PackageRevisionReconciler{}
	pr := &porchv1alpha2.PackageRevision{
		Spec: porchv1alpha2.PackageRevisionSpec{
			SubpackageOperation: &porchv1alpha2.SubpackageOperation{
				SubpackageDir: "../escape",
				CloneFrom: &porchv1alpha2.UpstreamPackage{
					UpstreamRef: &porchv1alpha2.PackageRevisionRef{Name: "upstream.pkg.v1"},
				},
			},
		},
		Status: porchv1alpha2.PackageRevisionStatus{CreationSource: "init"},
	}

	opType, _, err := r.selectSubpackageOperation(pr)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "invalid")
	assert.Empty(t, opType)
}

func TestSelectSubpackageOperationNoFieldsSet(t *testing.T) {
	r := &PackageRevisionReconciler{}
	pr := &porchv1alpha2.PackageRevision{
		Spec: porchv1alpha2.PackageRevisionSpec{
			SubpackageOperation: &porchv1alpha2.SubpackageOperation{
				SubpackageDir: "valid-dir",
			},
		},
		Status: porchv1alpha2.PackageRevisionStatus{CreationSource: "init"},
	}

	_, _, err := r.selectSubpackageOperation(pr)
	assert.ErrorContains(t, err, "has no fields set")
}

// TestSubpackageOperationIdempotentOnRepeat verifies that if the same SubpackageOperation
// is present on a PR across multiple consecutive reconcile invocations (e.g. the controller
// re-queues before the client clears the field), only the first invocation executes the
// operation and subsequent ones are silently skipped.
func TestSubpackageOperationIdempotentOnRepeat(t *testing.T) {
	r := &PackageRevisionReconciler{}

	pr := &porchv1alpha2.PackageRevision{
		Spec: porchv1alpha2.PackageRevisionSpec{
			SubpackageOperation: &porchv1alpha2.SubpackageOperation{
				SubpackageDir: "my-subpkg",
				CloneFrom: &porchv1alpha2.UpstreamPackage{
					UpstreamRef: &porchv1alpha2.PackageRevisionRef{Name: "upstream.pkg.v1"},
				},
			},
		},
	}

	parentResources := map[string]string{"Kptfile": "parent"}
	subpkgResources := map[string]string{"Kptfile": "subpkg-kptfile", "resource.yaml": "content"}

	// First invocation: operation not yet executed — should NOT be skipped.
	assert.False(t, r.shouldSkipSubpackageOperation(pr), "first invocation should not be skipped")

	result1, err := r.insertSubpackageResourcesInDraftResources(context.Background(), pr, copyMap(parentResources), subpkgResources)
	require.NoError(t, err)
	assert.Contains(t, result1, "my-subpkg/Kptfile")
	assert.Contains(t, result1, "my-subpkg/resource.yaml")

	// Simulate the controller writing the hash to status after successful execution.
	pr.Status.LastSubpackageOperationHash = r.getSubpackageOperationHash(pr)

	// Second invocation: same SubpackageOperation still on spec — should be skipped.
	assert.True(t, r.shouldSkipSubpackageOperation(pr), "second invocation with same operation should be skipped")

	// upsertSubpackageResourcesInDraftResources must return the parent unchanged on skip.
	parentWithSubpkg := copyMap(result1)
	result2, err := r.upsertSubpackageResourcesInDraftResources(context.Background(), pr, parentWithSubpkg, subpkgResources)
	require.NoError(t, err)
	assert.Equal(t, parentWithSubpkg, result2, "resources must be unchanged on second invocation")

	// Third invocation: still the same operation — still skipped.
	assert.True(t, r.shouldSkipSubpackageOperation(pr), "third invocation with same operation should be skipped")

	result3, err := r.upsertSubpackageResourcesInDraftResources(context.Background(), pr, copyMap(result1), subpkgResources)
	require.NoError(t, err)
	assert.Equal(t, result1, result3, "resources must be unchanged on third invocation")
}

// copyMap returns a shallow copy of m so tests don't mutate shared state.
func copyMap(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func TestReconcileSubpackageOperationSkippedWhenNil(t *testing.T) {
	r := &PackageRevisionReconciler{}
	pr := &porchv1alpha2.PackageRevision{
		Spec: porchv1alpha2.PackageRevisionSpec{},
	}
	result, err := r.reconcileSubpackageOperation(t.Context(), pr, testRepoKey)
	assert.NoError(t, err)
	assert.Nil(t, result)
}

func TestReconcileSubpackageOperationSkippedWhenAlreadyExecuted(t *testing.T) {
	r := &PackageRevisionReconciler{}
	pr := &porchv1alpha2.PackageRevision{
		Spec: porchv1alpha2.PackageRevisionSpec{
			SubpackageOperation: &porchv1alpha2.SubpackageOperation{
				SubpackageDir: "my-subpkg",
				CloneFrom: &porchv1alpha2.UpstreamPackage{
					UpstreamRef: &porchv1alpha2.PackageRevisionRef{Name: "upstream.pkg.v1"},
				},
			},
		},
	}
	// Pre-set the hash so the operation is considered already executed.
	pr.Status.LastSubpackageOperationHash = r.getSubpackageOperationHash(pr)

	result, err := r.reconcileSubpackageOperation(t.Context(), pr, testRepoKey)
	assert.NoError(t, err)
	assert.Nil(t, result)
}

func TestReconcileSubpackageOperationInvalidSubpackageDir(t *testing.T) {
	mockClient := mockclient.NewMockClient(t)
	mockStatusWriter := mockclient.NewMockSubResourceWriter(t)
	mockStatusWriter.EXPECT().Patch(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)
	mockClient.EXPECT().Status().Return(mockStatusWriter)

	r := &PackageRevisionReconciler{
		Client:        mockClient,
		ContentAccess: mockrepository.NewMockPackageContentAccess(t),
	}
	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: readyObjectMeta("test-pr", "default", "my-repo"),
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "my-pkg",
			RepositoryName: "my-repo",
			WorkspaceName:  "ws-1",
			SubpackageOperation: &porchv1alpha2.SubpackageOperation{
				SubpackageDir: "/absolute-path",
				CloneFrom: &porchv1alpha2.UpstreamPackage{
					UpstreamRef: &porchv1alpha2.PackageRevisionRef{Name: "upstream.pkg.v1"},
				},
			},
		},
	}

	result, err := r.reconcileSubpackageOperation(t.Context(), pr, testRepoKey)
	assert.Error(t, err)
	assert.Nil(t, result)
	assert.Contains(t, err.Error(), "invalid")
}

func TestReconcileSubpackageOperationComposeNameError(t *testing.T) {
	// INVALID-UPPERCASE fails IsValidSubpackageDir (uppercase is not DNS1123 compliant),
	// so reconcileSubpackageOperation returns an error at the validation stage.
	mockClient := mockclient.NewMockClient(t)
	mockStatusWriter := mockclient.NewMockSubResourceWriter(t)
	mockStatusWriter.EXPECT().Patch(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)
	mockClient.EXPECT().Status().Return(mockStatusWriter)

	r := &PackageRevisionReconciler{
		Client:        mockClient,
		ContentAccess: mockrepository.NewMockPackageContentAccess(t),
	}

	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: readyObjectMeta("test-pr", "default", "my-repo"),
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "my-pkg",
			RepositoryName: "my-repo",
			WorkspaceName:  "ws-1",
			SubpackageOperation: &porchv1alpha2.SubpackageOperation{
				SubpackageDir: "INVALID-UPPERCASE",
				CloneFrom: &porchv1alpha2.UpstreamPackage{
					UpstreamRef: &porchv1alpha2.PackageRevisionRef{Name: "my-repo.upstream-pkg.v1"},
				},
			},
		},
		Status: porchv1alpha2.PackageRevisionStatus{CreationSource: "init"},
	}

	result, err := r.reconcileSubpackageOperation(t.Context(), pr, testRepoKey)
	assert.Error(t, err)
	assert.Nil(t, result)
	assert.Contains(t, err.Error(), "invalid")
}

func TestReconcileSubpackageOperationSuccessfulClone(t *testing.T) {
	ctx := t.Context()

	upstreamPR := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "my-repo.upstream-pkg.v1", Namespace: "default"},
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "upstream-pkg",
			RepositoryName: "my-repo",
			WorkspaceName:  "v1",
			Lifecycle:      porchv1alpha2.PackageRevisionLifecyclePublished,
		},
	}

	mockClient := mockclient.NewMockClient(t)
	// Get upstream PR for clone
	mockClient.EXPECT().Get(mock.Anything, client.ObjectKey{Namespace: "default", Name: "my-repo.upstream-pkg.v1"}, mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Run(func(_ context.Context, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) {
			*obj.(*porchv1alpha2.PackageRevision) = *upstreamPR
		}).Return(nil)
	// Note: the latest-revision label is now backfilled at the top of Reconcile
	// (self-healing), not inside the source/subpackage path, so reconcileSubpackageOperation
	// (called directly here) performs no label Patch.

	upstreamContent := mockrepository.NewMockPackageContent(t)
	upstreamContent.EXPECT().GetResourceContents(mock.Anything).Return(map[string]string{
		"Kptfile":       "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: upstream-pkg\n",
		"resource.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: sub-cm\n",
	}, nil)
	upstreamContent.EXPECT().GetLock(mock.Anything).Return(
		kptfilev1.Upstream{Type: kptfilev1.GitOrigin, Git: &kptfilev1.Git{Repo: "https://example.com/repo.git", Ref: "v1", Directory: "/upstream-pkg"}},
		kptfilev1.Locator{Type: kptfilev1.GitOrigin, Git: &kptfilev1.GitLock{Repo: "https://example.com/repo.git", Ref: "v1", Directory: "/upstream-pkg", Commit: "abc123"}},
		nil,
	)

	parentContent := mockrepository.NewMockPackageContent(t)
	parentContent.EXPECT().GetResourceContents(mock.Anything).Return(map[string]string{
		"Kptfile":     "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: my-pkg\n",
		"parent.yaml": "parent-resource",
	}, nil)

	afterCloseContent := mockrepository.NewMockPackageContent(t)
	afterCloseContent.EXPECT().Lifecycle(mock.Anything).Return("Draft").Maybe()
	setupMockContentDefaults(afterCloseContent)

	mockDraft := &fakeDraftSlim{}

	mockCache := mockrepository.NewMockPackageContentAccess(t)
	// Get upstream package content
	mockCache.EXPECT().GetPackageContent(mock.Anything, key.RepositoryKey{Namespace: "default", Name: "my-repo"}, "upstream-pkg", "v1").Return(upstreamContent, nil)
	// Get parent resources
	mockCache.EXPECT().GetPackageContent(mock.Anything, testRepoKey, "my-pkg", "ws-1").Return(parentContent, nil).Once()
	// CreateDraftFromExisting
	mockCache.EXPECT().CreateDraftFromExisting(mock.Anything, testRepoKey, "my-pkg", "ws-1").Return(mockDraft, nil)
	// CloseDraft
	mockCache.EXPECT().CloseDraft(mock.Anything, testRepoKey, mockDraft, 0).Return(nil)
	// Read back after close
	mockCache.EXPECT().GetPackageContent(mock.Anything, testRepoKey, "my-pkg", "ws-1").Return(afterCloseContent, nil).Once()

	// finalizeDraftAndUpdateStatus calls updateStatus + updateRenderStatus (2 Status() calls)
	// updateStatusWithRetry also does a Get to verify the hash landed.
	mockStatusWriter := mockclient.NewMockSubResourceWriter(t)
	mockStatusWriter.EXPECT().Patch(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Times(2)
	mockClient.EXPECT().Status().Return(mockStatusWriter).Times(2)

	r := &PackageRevisionReconciler{
		Client:        mockClient,
		ContentAccess: mockCache,
	}

	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: readyObjectMeta("test-pr", "default", "my-repo"),
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "my-pkg",
			RepositoryName: "my-repo",
			WorkspaceName:  "ws-1",
			Lifecycle:      porchv1alpha2.PackageRevisionLifecycleDraft,
			SubpackageOperation: &porchv1alpha2.SubpackageOperation{
				SubpackageDir: "my-subpkg",
				CloneFrom: &porchv1alpha2.UpstreamPackage{
					UpstreamRef: &porchv1alpha2.PackageRevisionRef{Name: "my-repo.upstream-pkg.v1"},
				},
			},
		},
		Status: porchv1alpha2.PackageRevisionStatus{
			CreationSource: "init",
		},
	}

	// updateStatusWithRetry reads back the PR to verify LastSubpackageOperationHash landed.
	// Compute expected hash before calling reconcile.
	expectedHash := r.getSubpackageOperationHash(pr)
	mockClient.EXPECT().Get(mock.Anything, client.ObjectKey{Name: "test-pr", Namespace: "default"}, mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Run(func(_ context.Context, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) {
			obj.(*porchv1alpha2.PackageRevision).Status.LastSubpackageOperationHash = expectedHash
		}).Return(nil)

	result, err := r.reconcileSubpackageOperation(ctx, pr, testRepoKey)
	assert.NoError(t, err)
	require.NotNil(t, result)
	// Requeue with a delay so the render step is reliably retried after the draft closes.
	assert.Equal(t, reconciledRetryInterval, result.RequeueAfter)

	// Verify subpackage resources inserted under "my-subpkg/"
	assert.Contains(t, mockDraft.resources, "my-subpkg/Kptfile")
	assert.Contains(t, mockDraft.resources, "my-subpkg/resource.yaml")
	// Verify parent resources preserved
	assert.Contains(t, mockDraft.resources, "Kptfile")
	assert.Contains(t, mockDraft.resources, "parent.yaml")
	// Verify Kptfile name was rewritten to the composed subpackage name
	assert.Contains(t, mockDraft.resources["my-subpkg/Kptfile"], "name: my-subpkg")
}

func TestReconcileSubpackageOperationCreateDraftFails(t *testing.T) {
	ctx := t.Context()

	upstreamPR := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "my-repo.upstream-pkg.v1", Namespace: "default"},
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "upstream-pkg",
			RepositoryName: "my-repo",
			WorkspaceName:  "v1",
			Lifecycle:      porchv1alpha2.PackageRevisionLifecyclePublished,
		},
	}

	mockClient := mockclient.NewMockClient(t)
	mockClient.EXPECT().Get(mock.Anything, client.ObjectKey{Namespace: "default", Name: "my-repo.upstream-pkg.v1"}, mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Run(func(_ context.Context, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) {
			*obj.(*porchv1alpha2.PackageRevision) = *upstreamPR
		}).Return(nil)

	upstreamContent := mockrepository.NewMockPackageContent(t)
	upstreamContent.EXPECT().GetResourceContents(mock.Anything).Return(map[string]string{
		"Kptfile": "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: upstream-pkg\n",
	}, nil)
	upstreamContent.EXPECT().GetLock(mock.Anything).Return(kptfilev1.Upstream{}, kptfilev1.Locator{}, nil)

	parentContent := mockrepository.NewMockPackageContent(t)
	parentContent.EXPECT().GetResourceContents(mock.Anything).Return(map[string]string{
		"Kptfile": "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: my-pkg\n",
	}, nil)

	mockCache := mockrepository.NewMockPackageContentAccess(t)
	mockCache.EXPECT().GetPackageContent(mock.Anything, key.RepositoryKey{Namespace: "default", Name: "my-repo"}, "upstream-pkg", "v1").Return(upstreamContent, nil)
	mockCache.EXPECT().GetPackageContent(mock.Anything, testRepoKey, "my-pkg", "ws-1").Return(parentContent, nil)
	mockCache.EXPECT().CreateDraftFromExisting(mock.Anything, testRepoKey, "my-pkg", "ws-1").Return(nil, errors.New("draft creation failed"))

	mockStatusWriter := mockclient.NewMockSubResourceWriter(t)
	mockStatusWriter.EXPECT().Patch(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)
	mockClient.EXPECT().Status().Return(mockStatusWriter)

	r := &PackageRevisionReconciler{
		Client:        mockClient,
		ContentAccess: mockCache,
	}

	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: readyObjectMeta("test-pr", "default", "my-repo"),
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "my-pkg",
			RepositoryName: "my-repo",
			WorkspaceName:  "ws-1",
			SubpackageOperation: &porchv1alpha2.SubpackageOperation{
				SubpackageDir: "my-subpkg",
				CloneFrom: &porchv1alpha2.UpstreamPackage{
					UpstreamRef: &porchv1alpha2.PackageRevisionRef{Name: "my-repo.upstream-pkg.v1"},
				},
			},
		},
		Status: porchv1alpha2.PackageRevisionStatus{CreationSource: "init"},
	}

	result, err := r.reconcileSubpackageOperation(ctx, pr, testRepoKey)
	assert.Error(t, err)
	assert.Nil(t, result)
	assert.Contains(t, err.Error(), "create draft on existing package revision")
}

func TestReconcileSubpackageOperationReadParentResourcesFails(t *testing.T) {
	ctx := t.Context()

	upstreamPR := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "my-repo.upstream-pkg.v1", Namespace: "default"},
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "upstream-pkg",
			RepositoryName: "my-repo",
			WorkspaceName:  "v1",
			Lifecycle:      porchv1alpha2.PackageRevisionLifecyclePublished,
		},
	}

	mockClient := mockclient.NewMockClient(t)
	mockClient.EXPECT().Get(mock.Anything, client.ObjectKey{Namespace: "default", Name: "my-repo.upstream-pkg.v1"}, mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Run(func(_ context.Context, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) {
			*obj.(*porchv1alpha2.PackageRevision) = *upstreamPR
		}).Return(nil)

	upstreamContent := mockrepository.NewMockPackageContent(t)
	upstreamContent.EXPECT().GetResourceContents(mock.Anything).Return(map[string]string{
		"Kptfile": "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: upstream-pkg\n",
	}, nil)
	upstreamContent.EXPECT().GetLock(mock.Anything).Return(kptfilev1.Upstream{}, kptfilev1.Locator{}, nil)

	mockCache := mockrepository.NewMockPackageContentAccess(t)
	mockCache.EXPECT().GetPackageContent(mock.Anything, key.RepositoryKey{Namespace: "default", Name: "my-repo"}, "upstream-pkg", "v1").Return(upstreamContent, nil)
	// Reading parent fails
	mockCache.EXPECT().GetPackageContent(mock.Anything, testRepoKey, "my-pkg", "ws-1").Return(nil, errors.New("cache unavailable"))

	mockStatusWriter := mockclient.NewMockSubResourceWriter(t)
	mockStatusWriter.EXPECT().Patch(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)
	mockClient.EXPECT().Status().Return(mockStatusWriter)

	r := &PackageRevisionReconciler{
		Client:        mockClient,
		ContentAccess: mockCache,
	}

	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: readyObjectMeta("test-pr", "default", "my-repo"),
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "my-pkg",
			RepositoryName: "my-repo",
			WorkspaceName:  "ws-1",
			SubpackageOperation: &porchv1alpha2.SubpackageOperation{
				SubpackageDir: "my-subpkg",
				CloneFrom: &porchv1alpha2.UpstreamPackage{
					UpstreamRef: &porchv1alpha2.PackageRevisionRef{Name: "my-repo.upstream-pkg.v1"},
				},
			},
		},
		Status: porchv1alpha2.PackageRevisionStatus{CreationSource: "init"},
	}

	result, err := r.reconcileSubpackageOperation(ctx, pr, testRepoKey)
	assert.Error(t, err)
	assert.Nil(t, result)
	assert.Contains(t, err.Error(), "failed to read parent resources")
}

func TestReconcileSubpackageOperationKptfileParseError(t *testing.T) {
	ctx := t.Context()

	upstreamPR := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "my-repo.upstream-pkg.v1", Namespace: "default"},
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "upstream-pkg",
			RepositoryName: "my-repo",
			WorkspaceName:  "v1",
			Lifecycle:      porchv1alpha2.PackageRevisionLifecyclePublished,
		},
	}

	mockClient := mockclient.NewMockClient(t)
	mockClient.EXPECT().Get(mock.Anything, client.ObjectKey{Namespace: "default", Name: "my-repo.upstream-pkg.v1"}, mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Run(func(_ context.Context, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) {
			*obj.(*porchv1alpha2.PackageRevision) = *upstreamPR
		}).Return(nil)

	// Upstream content has an invalid Kptfile — UpdateKptfileUpstream succeeds (it only needs
	// the key to exist) but kptfileko.NewFromPackage fails to parse the malformed YAML.
	upstreamContent := mockrepository.NewMockPackageContent(t)
	upstreamContent.EXPECT().GetResourceContents(mock.Anything).Return(map[string]string{
		"Kptfile": "{{not: valid: yaml",
	}, nil)
	upstreamContent.EXPECT().GetLock(mock.Anything).Return(kptfilev1.Upstream{}, kptfilev1.Locator{}, nil)

	mockCache := mockrepository.NewMockPackageContentAccess(t)
	mockCache.EXPECT().GetPackageContent(mock.Anything, key.RepositoryKey{Namespace: "default", Name: "my-repo"}, "upstream-pkg", "v1").Return(upstreamContent, nil)

	mockStatusWriter := mockclient.NewMockSubResourceWriter(t)
	mockStatusWriter.EXPECT().Patch(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)
	mockClient.EXPECT().Status().Return(mockStatusWriter)

	r := &PackageRevisionReconciler{
		Client:        mockClient,
		ContentAccess: mockCache,
	}

	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: readyObjectMeta("test-pr", "default", "my-repo"),
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "my-pkg",
			RepositoryName: "my-repo",
			WorkspaceName:  "ws-1",
			SubpackageOperation: &porchv1alpha2.SubpackageOperation{
				SubpackageDir: "my-subpkg",
				CloneFrom: &porchv1alpha2.UpstreamPackage{
					UpstreamRef: &porchv1alpha2.PackageRevisionRef{Name: "my-repo.upstream-pkg.v1"},
				},
			},
		},
		Status: porchv1alpha2.PackageRevisionStatus{CreationSource: "init"},
	}

	result, err := r.reconcileSubpackageOperation(ctx, pr, testRepoKey)
	assert.Error(t, err)
	assert.Nil(t, result)
	// Error comes from either UpdateKptfileUpstream (clone path) or kptfileko.NewFromPackage.
	assert.Contains(t, err.Error(), "Kptfile")
}

func TestReconcileSubpackageOperationSuccessWritesHash(t *testing.T) {
	ctx := t.Context()

	upstreamPR := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "my-repo.upstream-pkg.v1", Namespace: "default"},
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "upstream-pkg",
			RepositoryName: "my-repo",
			WorkspaceName:  "v1",
			Lifecycle:      porchv1alpha2.PackageRevisionLifecyclePublished,
		},
	}

	mockClient := mockclient.NewMockClient(t)
	mockClient.EXPECT().Get(mock.Anything, client.ObjectKey{Namespace: "default", Name: "my-repo.upstream-pkg.v1"}, mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Run(func(_ context.Context, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) {
			*obj.(*porchv1alpha2.PackageRevision) = *upstreamPR
		}).Return(nil)
	// Note: the latest-revision label is backfilled at the top of Reconcile now, not
	// in the source/subpackage path, so this direct reconcileSubpackageOperation call
	// performs no label Patch on the main client.

	upstreamContent := mockrepository.NewMockPackageContent(t)
	upstreamContent.EXPECT().GetResourceContents(mock.Anything).Return(map[string]string{
		"Kptfile": "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: upstream-pkg\n",
	}, nil)
	upstreamContent.EXPECT().GetLock(mock.Anything).Return(kptfilev1.Upstream{}, kptfilev1.Locator{}, nil)

	parentContent := mockrepository.NewMockPackageContent(t)
	parentContent.EXPECT().GetResourceContents(mock.Anything).Return(map[string]string{
		"Kptfile": "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: my-pkg\n",
	}, nil)

	afterCloseContent := mockrepository.NewMockPackageContent(t)
	afterCloseContent.EXPECT().Lifecycle(mock.Anything).Return("Draft").Maybe()
	setupMockContentDefaults(afterCloseContent)

	mockDraft := &fakeDraftSlim{}

	mockCache := mockrepository.NewMockPackageContentAccess(t)
	mockCache.EXPECT().GetPackageContent(mock.Anything, key.RepositoryKey{Namespace: "default", Name: "my-repo"}, "upstream-pkg", "v1").Return(upstreamContent, nil)
	mockCache.EXPECT().GetPackageContent(mock.Anything, testRepoKey, "my-pkg", "ws-1").Return(parentContent, nil).Once()
	mockCache.EXPECT().CreateDraftFromExisting(mock.Anything, testRepoKey, "my-pkg", "ws-1").Return(mockDraft, nil)
	mockCache.EXPECT().CloseDraft(mock.Anything, testRepoKey, mockDraft, 0).Return(nil)
	mockCache.EXPECT().GetPackageContent(mock.Anything, testRepoKey, "my-pkg", "ws-1").Return(afterCloseContent, nil).Once()

	// finalizeDraftAndUpdateStatus makes two Status patches: updateStatus then updateRenderStatus.
	// Capture the first one (updateStatus) which carries LastSubpackageOperationHash.
	var capturedStatus porchv1alpha2.PackageRevisionStatus
	mockStatusWriter := mockclient.NewMockSubResourceWriter(t)
	mockStatusWriter.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything, mock.Anything, mock.Anything).
		Run(func(_ context.Context, obj client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) {
			if capturedStatus.LastSubpackageOperationHash == "" {
				capturedStatus = obj.(*porchv1alpha2.PackageRevision).Status
			}
		}).Return(nil).Times(2)
	mockClient.EXPECT().Status().Return(mockStatusWriter).Times(2)

	r := &PackageRevisionReconciler{
		Client:        mockClient,
		ContentAccess: mockCache,
	}

	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: readyObjectMeta("test-pr", "default", "my-repo"),
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "my-pkg",
			RepositoryName: "my-repo",
			WorkspaceName:  "ws-1",
			Lifecycle:      porchv1alpha2.PackageRevisionLifecycleDraft,
			SubpackageOperation: &porchv1alpha2.SubpackageOperation{
				SubpackageDir: "my-subpkg",
				CloneFrom: &porchv1alpha2.UpstreamPackage{
					UpstreamRef: &porchv1alpha2.PackageRevisionRef{Name: "my-repo.upstream-pkg.v1"},
				},
			},
		},
		Status: porchv1alpha2.PackageRevisionStatus{CreationSource: "init"},
	}

	expectedHash := r.getSubpackageOperationHash(pr)

	// updateStatusWithRetry reads back the PR to verify LastSubpackageOperationHash landed.
	mockClient.EXPECT().Get(mock.Anything, client.ObjectKey{Name: "test-pr", Namespace: "default"}, mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Run(func(_ context.Context, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) {
			obj.(*porchv1alpha2.PackageRevision).Status.LastSubpackageOperationHash = expectedHash
		}).Return(nil)

	_, err := r.reconcileSubpackageOperation(ctx, pr, testRepoKey)
	assert.NoError(t, err)
	assert.Equal(t, expectedHash, capturedStatus.LastSubpackageOperationHash)
	// CreationSource must not be overwritten by a subpackage operation.
	assert.Equal(t, "init", capturedStatus.CreationSource)
}

// TestReconcileSubpackageOperationStatusNotConfirmedRequeues verifies that when the
// completion marker can't be confirmed on readback (informer cache lagging), and
// the Pending streak hasn't exceeded the deadline, finalizeDraftAndUpdateStatus
// REQUEUES rather than terminally failing — the cached read often lags under load
// while the write actually landed.
func TestReconcileSubpackageOperationStatusNotConfirmedRequeues(t *testing.T) {
	ctx := t.Context()

	upstreamPR := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "my-repo.upstream-pkg.v1", Namespace: "default"},
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "upstream-pkg",
			RepositoryName: "my-repo",
			WorkspaceName:  "v1",
			Lifecycle:      porchv1alpha2.PackageRevisionLifecyclePublished,
		},
	}

	mockClient := mockclient.NewMockClient(t)
	mockClient.EXPECT().Get(mock.Anything, client.ObjectKey{Namespace: "default", Name: "my-repo.upstream-pkg.v1"}, mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Run(func(_ context.Context, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) {
			*obj.(*porchv1alpha2.PackageRevision) = *upstreamPR
		}).Return(nil)

	upstreamContent := mockrepository.NewMockPackageContent(t)
	upstreamContent.EXPECT().GetResourceContents(mock.Anything).Return(map[string]string{
		"Kptfile": "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: upstream-pkg\n",
	}, nil)
	upstreamContent.EXPECT().GetLock(mock.Anything).Return(kptfilev1.Upstream{}, kptfilev1.Locator{}, nil)

	parentContent := mockrepository.NewMockPackageContent(t)
	parentContent.EXPECT().GetResourceContents(mock.Anything).Return(map[string]string{
		"Kptfile": "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: my-pkg\n",
	}, nil)

	afterCloseContent := mockrepository.NewMockPackageContent(t)
	afterCloseContent.EXPECT().Lifecycle(mock.Anything).Return("Draft").Maybe()
	setupMockContentDefaults(afterCloseContent)

	mockDraft := &fakeDraftSlim{}

	mockCache := mockrepository.NewMockPackageContentAccess(t)
	mockCache.EXPECT().GetPackageContent(mock.Anything, key.RepositoryKey{Namespace: "default", Name: "my-repo"}, "upstream-pkg", "v1").Return(upstreamContent, nil)
	mockCache.EXPECT().GetPackageContent(mock.Anything, testRepoKey, "my-pkg", "ws-1").Return(parentContent, nil).Once()
	mockCache.EXPECT().CreateDraftFromExisting(mock.Anything, testRepoKey, "my-pkg", "ws-1").Return(mockDraft, nil)
	mockCache.EXPECT().CloseDraft(mock.Anything, testRepoKey, mockDraft, 0).Return(nil)
	mockCache.EXPECT().GetPackageContent(mock.Anything, testRepoKey, "my-pkg", "ws-1").Return(afterCloseContent, nil).Once()

	// updateStatus patch succeeds, but the readback never reflects the hash, so
	// updateStatusWithRetry exhausts its budget and returns an error.
	mockStatusWriter := mockclient.NewMockSubResourceWriter(t)
	mockStatusWriter.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything, mock.Anything, mock.Anything).Return(nil).Maybe()
	mockClient.EXPECT().Status().Return(mockStatusWriter).Maybe()

	// Readback returns the PR WITHOUT the LastSubpackageOperationHash set → never confirmed.
	mockClient.EXPECT().Get(mock.Anything, client.ObjectKey{Name: "test-pr", Namespace: "default"}, mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Run(func(_ context.Context, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) {
			obj.(*porchv1alpha2.PackageRevision).Status.CreationSource = "init"
			// LastSubpackageOperationHash deliberately left empty.
		}).Return(nil)

	r := &PackageRevisionReconciler{
		Client:        mockClient,
		ContentAccess: mockCache,
	}

	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: readyObjectMeta("test-pr", "default", "my-repo"),
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "my-pkg",
			RepositoryName: "my-repo",
			WorkspaceName:  "ws-1",
			Lifecycle:      porchv1alpha2.PackageRevisionLifecycleDraft,
			SubpackageOperation: &porchv1alpha2.SubpackageOperation{
				SubpackageDir: "my-subpkg",
				CloneFrom: &porchv1alpha2.UpstreamPackage{
					UpstreamRef: &porchv1alpha2.PackageRevisionRef{Name: "my-repo.upstream-pkg.v1"},
				},
			},
		},
		Status: porchv1alpha2.PackageRevisionStatus{CreationSource: "init"},
	}

	result, err := r.reconcileSubpackageOperation(ctx, pr, testRepoKey)

	// Within the deadline (no prior Pending streak), an unconfirmed status requeues
	// so the next reconcile re-confirms once the cache catches up — not a terminal
	// failure.
	assert.NoError(t, err)
	require.NotNil(t, result)
	assert.Equal(t, reconciledRetryInterval, result.RequeueAfter)
}

// TestReconcileSubpackageOperationStatusNotConfirmedMarksFailedPastDeadline verifies
// that once the completion-status confirmation has been failing (Ready=Pending)
// for longer than TransientErrorRetryDeadline, finalizeDraftAndUpdateStatus
// escalates to a terminal failure and stops requeuing.
func TestReconcileSubpackageOperationStatusNotConfirmedMarksFailedPastDeadline(t *testing.T) {
	ctx := t.Context()

	upstreamPR := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "my-repo.upstream-pkg.v1", Namespace: "default"},
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "upstream-pkg",
			RepositoryName: "my-repo",
			WorkspaceName:  "v1",
			Lifecycle:      porchv1alpha2.PackageRevisionLifecyclePublished,
		},
	}

	mockClient := mockclient.NewMockClient(t)
	mockClient.EXPECT().Get(mock.Anything, client.ObjectKey{Namespace: "default", Name: "my-repo.upstream-pkg.v1"}, mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Run(func(_ context.Context, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) {
			*obj.(*porchv1alpha2.PackageRevision) = *upstreamPR
		}).Return(nil)

	upstreamContent := mockrepository.NewMockPackageContent(t)
	upstreamContent.EXPECT().GetResourceContents(mock.Anything).Return(map[string]string{
		"Kptfile": "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: upstream-pkg\n",
	}, nil)
	upstreamContent.EXPECT().GetLock(mock.Anything).Return(kptfilev1.Upstream{}, kptfilev1.Locator{}, nil)

	parentContent := mockrepository.NewMockPackageContent(t)
	parentContent.EXPECT().GetResourceContents(mock.Anything).Return(map[string]string{
		"Kptfile": "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: my-pkg\n",
	}, nil)

	afterCloseContent := mockrepository.NewMockPackageContent(t)
	afterCloseContent.EXPECT().Lifecycle(mock.Anything).Return("Draft").Maybe()
	setupMockContentDefaults(afterCloseContent)

	mockDraft := &fakeDraftSlim{}

	mockCache := mockrepository.NewMockPackageContentAccess(t)
	mockCache.EXPECT().GetPackageContent(mock.Anything, key.RepositoryKey{Namespace: "default", Name: "my-repo"}, "upstream-pkg", "v1").Return(upstreamContent, nil)
	mockCache.EXPECT().GetPackageContent(mock.Anything, testRepoKey, "my-pkg", "ws-1").Return(parentContent, nil).Once()
	mockCache.EXPECT().CreateDraftFromExisting(mock.Anything, testRepoKey, "my-pkg", "ws-1").Return(mockDraft, nil)
	mockCache.EXPECT().CloseDraft(mock.Anything, testRepoKey, mockDraft, 0).Return(nil)
	mockCache.EXPECT().GetPackageContent(mock.Anything, testRepoKey, "my-pkg", "ws-1").Return(afterCloseContent, nil).Once()

	mockStatusWriter := mockclient.NewMockSubResourceWriter(t)
	mockStatusWriter.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything, mock.Anything, mock.Anything).Return(nil).Maybe()
	mockClient.EXPECT().Status().Return(mockStatusWriter).Maybe()

	// Readback never shows the hash → never confirmed.
	mockClient.EXPECT().Get(mock.Anything, client.ObjectKey{Name: "test-pr", Namespace: "default"}, mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Run(func(_ context.Context, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) {
			obj.(*porchv1alpha2.PackageRevision).Status.CreationSource = "init"
		}).Return(nil)

	r := &PackageRevisionReconciler{
		Client:        mockClient,
		ContentAccess: mockCache,
		Cfg: configtypes.PackageRevisionController{
			TransientErrorRetryDeadline: defaultTransientErrorRetryDeadline,
		},
	}

	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: readyObjectMeta("test-pr", "default", "my-repo"),
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "my-pkg",
			RepositoryName: "my-repo",
			WorkspaceName:  "ws-1",
			Lifecycle:      porchv1alpha2.PackageRevisionLifecycleDraft,
			SubpackageOperation: &porchv1alpha2.SubpackageOperation{
				SubpackageDir: "my-subpkg",
				CloneFrom: &porchv1alpha2.UpstreamPackage{
					UpstreamRef: &porchv1alpha2.PackageRevisionRef{Name: "my-repo.upstream-pkg.v1"},
				},
			},
		},
		Status: porchv1alpha2.PackageRevisionStatus{
			CreationSource: "init",
			// Transient-retry streak started well before the deadline → escalate to Failed.
			Conditions: []metav1.Condition{{
				Type:               porchv1alpha2.ConditionReady,
				Status:             metav1.ConditionFalse,
				Reason:             transientRetryReasonInternal,
				LastTransitionTime: metav1.NewTime(time.Now().Add(-2 * defaultTransientErrorRetryDeadline.Duration)),
			}},
		},
	}

	result, err := r.reconcileSubpackageOperation(ctx, pr, testRepoKey)

	// Past the deadline: terminal failure, no requeue.
	assert.Error(t, err)
	assert.Nil(t, result)
}

func TestReconcileSubpackageOperationConflictWithExistingContent(t *testing.T) {
	ctx := t.Context()

	upstreamPR := &porchv1alpha2.PackageRevision{
		ObjectMeta: metav1.ObjectMeta{Name: "my-repo.upstream-pkg.v1", Namespace: "default"},
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "upstream-pkg",
			RepositoryName: "my-repo",
			WorkspaceName:  "v1",
			Lifecycle:      porchv1alpha2.PackageRevisionLifecyclePublished,
		},
	}

	mockClient := mockclient.NewMockClient(t)
	mockClient.EXPECT().Get(mock.Anything, client.ObjectKey{Namespace: "default", Name: "my-repo.upstream-pkg.v1"}, mock.AnythingOfType("*v1alpha2.PackageRevision")).
		Run(func(_ context.Context, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) {
			*obj.(*porchv1alpha2.PackageRevision) = *upstreamPR
		}).Return(nil)

	upstreamContent := mockrepository.NewMockPackageContent(t)
	upstreamContent.EXPECT().GetResourceContents(mock.Anything).Return(map[string]string{
		"Kptfile": "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: upstream-pkg\n",
	}, nil)
	upstreamContent.EXPECT().GetLock(mock.Anything).Return(kptfilev1.Upstream{}, kptfilev1.Locator{}, nil)

	// Parent already has content at "my-subpkg/"
	parentContent := mockrepository.NewMockPackageContent(t)
	parentContent.EXPECT().GetResourceContents(mock.Anything).Return(map[string]string{
		"Kptfile":                 "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: my-pkg\n",
		"my-subpkg/existing.yaml": "existing content",
	}, nil)

	mockCache := mockrepository.NewMockPackageContentAccess(t)
	mockCache.EXPECT().GetPackageContent(mock.Anything, key.RepositoryKey{Namespace: "default", Name: "my-repo"}, "upstream-pkg", "v1").Return(upstreamContent, nil)
	mockCache.EXPECT().GetPackageContent(mock.Anything, testRepoKey, "my-pkg", "ws-1").Return(parentContent, nil)

	mockStatusWriter := mockclient.NewMockSubResourceWriter(t)
	mockStatusWriter.EXPECT().Patch(mock.Anything, mock.AnythingOfType("*v1alpha2.PackageRevision"), mock.Anything, mock.Anything, mock.Anything).Return(nil)
	mockClient.EXPECT().Status().Return(mockStatusWriter)

	r := &PackageRevisionReconciler{
		Client:        mockClient,
		ContentAccess: mockCache,
	}

	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: readyObjectMeta("test-pr", "default", "my-repo"),
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "my-pkg",
			RepositoryName: "my-repo",
			WorkspaceName:  "ws-1",
			SubpackageOperation: &porchv1alpha2.SubpackageOperation{
				SubpackageDir: "my-subpkg",
				CloneFrom: &porchv1alpha2.UpstreamPackage{
					UpstreamRef: &porchv1alpha2.PackageRevisionRef{Name: "my-repo.upstream-pkg.v1"},
				},
			},
		},
		Status: porchv1alpha2.PackageRevisionStatus{CreationSource: "init"},
	}

	result, err := r.reconcileSubpackageOperation(ctx, pr, testRepoKey)
	assert.Error(t, err)
	assert.Nil(t, result)
	assert.Contains(t, err.Error(), "cannot clone subpackage into parent")
}

// TestReconcileSubpackageOperationNoFieldsSetFails verifies that a subpackage operation
// with a valid directory but neither cloneFrom nor upgrade set is marked failed.
func TestReconcileSubpackageOperationNoFieldsSetFails(t *testing.T) {
	mockClient := mockclient.NewMockClient(t)
	mockStatusWriter := mockclient.NewMockSubResourceWriter(t)
	mockStatusWriter.EXPECT().Patch(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)
	mockClient.EXPECT().Status().Return(mockStatusWriter)

	r := &PackageRevisionReconciler{
		Client:        mockClient,
		ContentAccess: mockrepository.NewMockPackageContentAccess(t),
	}
	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: readyObjectMeta("test-pr", "default", "my-repo"),
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:         "my-pkg",
			RepositoryName:      "my-repo",
			WorkspaceName:       "ws-1",
			SubpackageOperation: &porchv1alpha2.SubpackageOperation{SubpackageDir: "my-subpkg"},
		},
	}

	result, err := r.reconcileSubpackageOperation(t.Context(), pr, testRepoKey)

	assert.ErrorContains(t, err, "has no fields set")
	assert.Nil(t, result)
}

func TestReconcileSubpackageOperationSkippedWhenPublished(t *testing.T) {
	for _, lifecycle := range []porchv1alpha2.PackageRevisionLifecycle{
		porchv1alpha2.PackageRevisionLifecyclePublished,
		porchv1alpha2.PackageRevisionLifecycleDeletionProposed,
	} {
		t.Run(string(lifecycle), func(t *testing.T) {
			r := newTestReconciler(t, mockclient.NewMockClient(t), mockrepository.NewMockPackageContentAccess(t))
			pr := &porchv1alpha2.PackageRevision{
				ObjectMeta: readyObjectMeta("test-pr", "default", "my-repo"),
				Spec: porchv1alpha2.PackageRevisionSpec{
					PackageName:    "my-pkg",
					RepositoryName: "my-repo",
					WorkspaceName:  "ws-1",
					Lifecycle:      lifecycle,
					SubpackageOperation: &porchv1alpha2.SubpackageOperation{
						SubpackageDir: "my-subpkg",
						Upgrade: &porchv1alpha2.PackageUpgradeSpec{
							NewUpstream:    porchv1alpha2.PackageRevisionRef{Name: "upstream.pkg.v2"},
							CurrentPackage: porchv1alpha2.PackageRevisionRef{Name: "sub.pkg.v1"},
						},
					},
				},
				Status: porchv1alpha2.PackageRevisionStatus{
					LastSubpackageOperationHash: "sha256:hash-from-older-release",
				},
			}

			result, err := r.reconcileSubpackageOperation(t.Context(), pr, testRepoKey)
			assert.NoError(t, err)
			assert.Nil(t, result)
		})
	}
}

func TestReconcileSubpackageOperationRunsWhenProposed(t *testing.T) {
	mockClient := mockclient.NewMockClient(t)
	mockStatusWriter := mockclient.NewMockSubResourceWriter(t)
	mockStatusWriter.EXPECT().Patch(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)
	mockClient.EXPECT().Status().Return(mockStatusWriter)

	r := &PackageRevisionReconciler{
		Client:        mockClient,
		ContentAccess: mockrepository.NewMockPackageContentAccess(t),
	}
	pr := &porchv1alpha2.PackageRevision{
		ObjectMeta: readyObjectMeta("test-pr", "default", "my-repo"),
		Spec: porchv1alpha2.PackageRevisionSpec{
			PackageName:    "my-pkg",
			RepositoryName: "my-repo",
			WorkspaceName:  "ws-1",
			Lifecycle:      porchv1alpha2.PackageRevisionLifecycleProposed,
			SubpackageOperation: &porchv1alpha2.SubpackageOperation{
				SubpackageDir: "/absolute-path",
				CloneFrom: &porchv1alpha2.UpstreamPackage{
					UpstreamRef: &porchv1alpha2.PackageRevisionRef{Name: "upstream.pkg.v1"},
				},
			},
		},
	}

	_, err := r.reconcileSubpackageOperation(t.Context(), pr, testRepoKey)
	assert.ErrorContains(t, err, "invalid")
}

func TestReconcileSubpackageUpgradeOnProposedParent(t *testing.T) {
	configMap := func(name string) string {
		return "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: " + name + "\n"
	}
	for name, tc := range map[string]struct {
		lastUpgradedTo string
		lastHash       string
	}{
		"never run":              {lastUpgradedTo: "v1"},
		"replayed after rollout": {lastUpgradedTo: "v2", lastHash: "sha256:recorded-before-rollout"},
	} {
		t.Run(name, func(t *testing.T) {
			pr := &porchv1alpha2.PackageRevision{
				ObjectMeta: readyObjectMeta("test-pr", "default", "my-repo"),
				Spec: porchv1alpha2.PackageRevisionSpec{
					PackageName:    "my-pkg",
					RepositoryName: "my-repo",
					WorkspaceName:  "ws-1",
					Lifecycle:      porchv1alpha2.PackageRevisionLifecycleProposed,
					SubpackageOperation: &porchv1alpha2.SubpackageOperation{
						SubpackageDir: "my-subpkg",
						Upgrade: &porchv1alpha2.PackageUpgradeSpec{
							NewUpstream: porchv1alpha2.PackageRevisionRef{Name: "upstream.pkg.v2"},
						},
					},
				},
				Status: porchv1alpha2.PackageRevisionStatus{LastSubpackageOperationHash: tc.lastHash},
			}
			pr.Spec.SubpackageOperation.Upgrade.CurrentPackage.Name = pr.Name
			stored := pr.DeepCopy()

			mc := mockclient.NewMockClient(t)
			mc.EXPECT().Get(mock.Anything, client.ObjectKeyFromObject(pr), mock.AnythingOfType("*v1alpha2.PackageRevision")).
				Run(func(_ context.Context, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) {
					*obj.(*porchv1alpha2.PackageRevision) = *stored.DeepCopy()
				}).Return(nil)
			var conditions []metav1.Condition
			sw := mockclient.NewMockSubResourceWriter(t)
			sw.EXPECT().Patch(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
				Run(func(_ context.Context, obj client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) {
					applied := obj.(*porchv1alpha2.PackageRevision).Status
					conditions = append(conditions, applied.Conditions...)
					if applied.LastSubpackageOperationHash != "" {
						stored.Status.LastSubpackageOperationHash = applied.LastSubpackageOperationHash
					}
				}).Return(nil)
			mc.EXPECT().Status().Return(sw)

			cache := mockrepository.NewMockPackageContentAccess(t)
			addedIn := map[string]string{"v1": "old", "v2": "new"}
			published := func(ws string) *mockrepository.MockPackageContent {
				expectGetPR(mc, "upstream.pkg."+ws, "upstream", ws, porchv1alpha2.PackageRevisionLifecyclePublished)
				return expectContent(t, cache, "upstream", ws, map[string]string{
					"Kptfile":             upstreamKptfile,
					addedIn[ws] + ".yaml": configMap(addedIn[ws]),
				})
			}
			expectNewUpstreamLock(published("v2"))
			if tc.lastUpgradedTo == "v1" {
				published("v1")
			}

			parent := mockrepository.NewMockPackageContent(t)
			parent.EXPECT().GetResourceContents(mock.Anything).Return(map[string]string{
				"Kptfile":          renderTestKptfile,
				"parent-only.yaml": configMap("parent"),
				"my-subpkg/Kptfile": strings.ReplaceAll(currentKptfile,
					"upstream.pkg.v1", "upstream.pkg."+tc.lastUpgradedTo),
				"my-subpkg/local.yaml":                              configMap("local"),
				"my-subpkg/" + addedIn[tc.lastUpgradedTo] + ".yaml": configMap(addedIn[tc.lastUpgradedTo]),
			}, nil)
			parent.EXPECT().Lifecycle(mock.Anything).Return(string(porchv1alpha2.PackageRevisionLifecycleProposed)).Maybe()
			parent.EXPECT().GetLock(mock.Anything).Return(kptfilev1.Upstream{}, kptfilev1.Locator{}, nil).Maybe()
			parent.EXPECT().GetUpstreamLock(mock.Anything).Return(kptfilev1.Upstream{}, kptfilev1.Locator{}, nil).Maybe()
			cache.EXPECT().GetPackageContent(mock.Anything, testRepoKey, "my-pkg", "ws-1").Return(parent, nil)
			draft := &fakeDraftSlim{}
			cache.EXPECT().CreateDraftFromExisting(mock.Anything, testRepoKey, "my-pkg", "ws-1").Return(draft, nil)
			cache.EXPECT().CloseDraft(mock.Anything, testRepoKey, draft, 0).Return(nil)

			_, err := newTestReconciler(t, mc, cache).Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(pr)})
			require.NoError(t, err)

			for _, c := range conditions {
				assert.NotEqual(t, porchv1alpha2.ReasonFailed, c.Reason, "%s: %s", c.Type, c.Message)
			}
			require.NotNil(t, draft.resources, "upgrade was not written to the package")
			assert.Contains(t, draft.resources, "parent-only.yaml")
			assert.Contains(t, draft.resources, "my-subpkg/local.yaml")
			assert.Contains(t, draft.resources, "my-subpkg/new.yaml")
			assert.NotContains(t, draft.resources, "my-subpkg/old.yaml")
			assert.Contains(t, draft.resources["my-subpkg/Kptfile"], "name: upstream.pkg.v2")
			assert.NotEqual(t, tc.lastHash, stored.Status.LastSubpackageOperationHash, "upgrade was not recorded as done")
		})
	}
}
