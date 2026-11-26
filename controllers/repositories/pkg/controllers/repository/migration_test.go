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
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/kptdev/porch/api/porch/key"
	porchapi "github.com/kptdev/porch/api/porch/v1alpha1"
	porchv1alpha2 "github.com/kptdev/porch/api/porch/v1alpha2"
	configapi "github.com/kptdev/porch/api/porchconfig/v1alpha1"
	configtypes "github.com/kptdev/porch/config/types"
	"github.com/kptdev/porch/pkg/prrstore"
	"github.com/kptdev/porch/pkg/repository"
	cachetypes "github.com/kptdev/porch/test/mockery/mocks/porch/pkg/cache/types"
	mockprrstore "github.com/kptdev/porch/test/mockery/mocks/porch/pkg/prrstore"
	repositorymocks "github.com/kptdev/porch/test/mockery/mocks/porch/pkg/repository"
)

// TestIsValidWorkspaceName tests the workspace name validation helper.
func TestIsValidWorkspaceName(t *testing.T) {
	tests := []struct {
		name      string
		input     string
		wantValid bool
	}{
		// Valid cases
		{
			name:      "simple lowercase",
			input:     "workspace",
			wantValid: true,
		},
		{
			name:      "with hyphen",
			input:     "my-workspace",
			wantValid: true,
		},
		{
			name:      "with numbers",
			input:     "ws1",
			wantValid: true,
		},
		{
			name:      "all numbers",
			input:     "123",
			wantValid: true,
		},
		{
			name:      "starts with number",
			input:     "1ws",
			wantValid: true,
		},
		{
			name:      "ends with number",
			input:     "ws1",
			wantValid: true,
		},
		{
			name:      "single char",
			input:     "a",
			wantValid: true,
		},

		// Invalid cases
		{
			name:      "empty string",
			input:     "",
			wantValid: false,
		},
		{
			name:      "contains underscore",
			input:     "my_workspace",
			wantValid: false,
		},
		{
			name:      "contains uppercase",
			input:     "MyWorkspace",
			wantValid: false,
		},
		{
			name:      "contains dot",
			input:     "my.workspace",
			wantValid: false,
		},
		{
			name:      "contains space",
			input:     "my workspace",
			wantValid: false,
		},
		{
			name:      "starts with hyphen",
			input:     "-workspace",
			wantValid: false,
		},
		{
			name:      "ends with hyphen",
			input:     "workspace-",
			wantValid: false,
		},
		{
			name:      "only hyphen",
			input:     "-",
			wantValid: false,
		},
		{
			name:      "exceeds max length (254 chars)",
			input:     "a" + string(make([]byte, 253)) + "b", // 255 total
			wantValid: false,
		},
		{
			name:      "contains special chars",
			input:     "ws@123",
			wantValid: false,
		},
		{
			name:      "contains slash",
			input:     "ws/123",
			wantValid: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := isValidWorkspaceName(tt.input)
			assert.Equal(t, tt.wantValid, got, "input: %q", tt.input)
		})
	}
}

// TestFilterValidDrafts tests the DB-only package filtering logic (both Draft and Proposed packages)
func TestFilterValidDrafts(t *testing.T) {
	tests := []struct {
		name          string
		inputDrafts   []string // workspace names
		expectedCount int
		expectedValid map[string]bool // workspace -> expected to be valid
	}{
		{
			name:          "all valid",
			expectedCount: 3,
			inputDrafts:   []string{"ws1", "ws-2", "valid"},
			expectedValid: map[string]bool{
				"ws1":   true,
				"ws-2":  true,
				"valid": true,
			},
		},
		{
			name:          "all invalid",
			expectedCount: 0,
			inputDrafts:   []string{"ws_1", "ws.2", "WS3"},
			expectedValid: map[string]bool{},
		},
		{
			name:          "mixed valid and invalid",
			expectedCount: 2,
			inputDrafts:   []string{"valid-1", "invalid_2", "valid-3"},
			expectedValid: map[string]bool{
				"valid-1": true,
				"valid-3": true,
			},
		},
		{
			name:          "empty input",
			expectedCount: 0,
			inputDrafts:   []string{},
			expectedValid: map[string]bool{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create mock PackageRevisions
			var drafts []repository.PackageRevision
			for i, ws := range tt.inputDrafts {
				mockPR := repositorymocks.NewMockPackageRevision(t)
				mockPR.On("Key").Return(key.PackageRevisionKey{
					PkgKey: key.PackageKey{
						Package: "pkg" + string(rune(i)),
						Path:    "packages/pkg" + string(rune(i)),
					},
					WorkspaceName: ws,
				})
				drafts = append(drafts, mockPR)
			}

			validDrafts := filterValidDraftsLogic(drafts)

			// Check count
			assert.Equal(t, tt.expectedCount, len(validDrafts), "filtered count mismatch")

			// Check which ones are valid
			for _, valid := range validDrafts {
				ws := valid.Key().WorkspaceName
				assert.True(t, tt.expectedValid[ws], "unexpected valid workspace: %s", ws)
			}
		})
	}
}

// TestOrchestrateMigrationSuccess tests the pure orchestration logic with no DB discovery error
func TestOrchestrateMigrationSuccess(t *testing.T) {

	// Create mock discovered packages
	discovered := make([]repository.PackageRevision, 3)
	for i := 0; i < 3; i++ {
		mock := repositorymocks.NewMockPackageRevision(t)
		mock.On("Key").Return(key.PackageRevisionKey{
			PkgKey: key.PackageKey{
				Package: fmt.Sprintf("discovered-%d", i),
			},
			WorkspaceName: "discovered-ws",
		})
		discovered[i] = mock
	}

	// Create mock DB-only packages with mix of valid and invalid workspaces
	var dbOnly []repository.PackageRevision
	validWSNames := []string{"ws1", "ws-2"}
	invalidWSNames := []string{"ws_invalid", "WS.bad"}

	for i, ws := range validWSNames {
		mock := repositorymocks.NewMockPackageRevision(t)
		mock.On("Key").Return(key.PackageRevisionKey{
			WorkspaceName: ws,
			PkgKey: key.PackageKey{
				Package: fmt.Sprintf("valid-%d", i),
			},
		})
		dbOnly = append(dbOnly, mock)
	}

	for i, ws := range invalidWSNames {
		mock := repositorymocks.NewMockPackageRevision(t)
		mock.On("Key").Return(key.PackageRevisionKey{
			WorkspaceName: ws,
			PkgKey: key.PackageKey{
				Package: fmt.Sprintf("invalid-%d", i),
			},
		})
		dbOnly = append(dbOnly, mock)
	}

	// Call orchestrateMigration with no error
	result := orchestrateMigration(discovered, dbOnly, nil)

	// Verify: discovered (3) + valid DB-only (2) = 5 total
	assert.Equal(t, 5, len(result.AllPackageRevisions), "should combine discovered + valid DB-only")
	assert.Equal(t, 3, result.DiscoveredCount, "should report discovered count")
	assert.Equal(t, 2, result.ValidDBOnlyCount, "should report valid DB-only count")
	assert.Equal(t, 2, result.SkippedCount, "should report skipped (invalid) count")
	assert.NoError(t, result.DBDiscoveryErr, "no error expected")
}

// TestOrchestrateMigrationDBDiscoveryError tests orchestration when DB discovery fails.
// On error, migration aborts DB-only merge and returns filtered discovered packages.
// This prevents accidental deletion of existing v1alpha2 CRDs if DB is temporarily unavailable
// while still validating workspace names to avoid invalid CRD creation.
func TestOrchestrateMigrationDBDiscoveryError(t *testing.T) {

	// Create discovered packages with mix of valid and invalid workspaces
	var discovered []repository.PackageRevision
	validWSNames := []string{"ws-valid"}
	invalidWSNames := []string{"WS.invalid", strings.Repeat("x", 64)} // exceeds 63 chars

	for i, ws := range validWSNames {
		mock := repositorymocks.NewMockPackageRevision(t)
		mock.On("Key").Return(key.PackageRevisionKey{
			WorkspaceName: ws,
			PkgKey: key.PackageKey{
				Package: fmt.Sprintf("valid-%d", i),
			},
		})
		discovered = append(discovered, mock)
	}

	for i, ws := range invalidWSNames {
		mock := repositorymocks.NewMockPackageRevision(t)
		mock.On("Key").Return(key.PackageRevisionKey{
			WorkspaceName: ws,
			PkgKey: key.PackageKey{
				Package: fmt.Sprintf("invalid-%d", i),
			},
		})
		discovered = append(discovered, mock)
	}

	// Simulate DB discovery error
	dbErr := fmt.Errorf("database connection failed")

	// Call orchestrateMigration with error
	result := orchestrateMigration(discovered, []repository.PackageRevision{}, dbErr)

	// Verify: on error, returns only filtered discovered packages (valid ones)
	// - 1 valid discovered package
	// - 0 DB-only (error means DB-only not attempted)
	// - 2 invalid packages skipped
	assert.Equal(t, 1, len(result.AllPackageRevisions), "should return only valid discovered packages on error")
	assert.Equal(t, 1, result.DiscoveredCount, "discovered count reflects filtering")
	assert.Equal(t, 0, result.ValidDBOnlyCount, "no DB-only packages on error path")
	assert.Equal(t, 2, result.SkippedCount, "2 invalid discovered packages skipped")
	assert.Equal(t, dbErr, result.DBDiscoveryErr, "error should be captured in result")
}

// TestOrchestrateMigrationAllDBOnlyInvalid tests when all DB-only packages are invalid
func TestOrchestrateMigrationAllDBOnlyInvalid(t *testing.T) {

	// Create discovered packages
	discovered := make([]repository.PackageRevision, 1)
	mock := repositorymocks.NewMockPackageRevision(t)
	mock.On("Key").Return(key.PackageRevisionKey{
		PkgKey: key.PackageKey{
			Package: "discovered-pkg",
		},
		WorkspaceName: "discovered-ws",
	})
	discovered[0] = mock

	// Create DB-only packages with invalid workspace names
	var dbOnly []repository.PackageRevision
	for i, ws := range []string{"invalid_1", "INVALID.2", "bad-@-name"} {
		mock := repositorymocks.NewMockPackageRevision(t)
		mock.On("Key").Return(key.PackageRevisionKey{
			WorkspaceName: ws,
			PkgKey: key.PackageKey{
				Package: fmt.Sprintf("invalid-%d", i),
			},
		})
		dbOnly = append(dbOnly, mock)
	}

	result := orchestrateMigration(discovered, dbOnly, nil)

	// Verify: only discovered packages, all DB-only filtered out
	assert.Equal(t, 1, len(result.AllPackageRevisions), "should only have discovered packages")
	assert.Equal(t, 1, result.DiscoveredCount, "discovered count correct")
	assert.Equal(t, 0, result.ValidDBOnlyCount, "no valid DB-only packages")
	assert.Equal(t, 3, result.SkippedCount, "all 3 DB-only packages skipped")
	assert.NoError(t, result.DBDiscoveryErr, "no error in orchestration itself")
	assert.Empty(t, result.DBOnly, "drafts with invalid workspace names are not copied")
}

// TestOrchestrateMigrationEmptyDiscovered tests with no discovered packages
func TestOrchestrateMigrationEmptyDiscovered(t *testing.T) {

	// Create DB-only packages
	var dbOnly []repository.PackageRevision
	for i, ws := range []string{"ws1", "ws-2"} {
		mock := repositorymocks.NewMockPackageRevision(t)
		mock.On("Key").Return(key.PackageRevisionKey{
			WorkspaceName: ws,
			PkgKey: key.PackageKey{
				Package: fmt.Sprintf("db-pkg-%d", i),
			},
		})
		dbOnly = append(dbOnly, mock)
	}

	result := orchestrateMigration([]repository.PackageRevision{}, dbOnly, nil)

	// Verify: only valid DB-only packages
	assert.Equal(t, 2, len(result.AllPackageRevisions), "should have DB-only packages")
	assert.Equal(t, 0, result.DiscoveredCount, "no discovered packages")
	assert.Equal(t, 2, result.ValidDBOnlyCount, "valid DB-only count correct")
	assert.Equal(t, 0, result.SkippedCount, "no skipped packages")
}

// TestOrchestrateMigrationDeduplication tests deduplication when same package in both sources
func TestOrchestrateMigrationDeduplication(t *testing.T) {

	// Create shared package key
	sharedKey := key.PackageRevisionKey{
		PkgKey: key.PackageKey{
			RepoKey: key.RepositoryKey{Name: "repo", Namespace: "ns"},
			Package: "shared-pkg",
			Path:    "path",
		},
		WorkspaceName: "ws1",
		Revision:      1,
	}

	// Git-discovered package (Draft pushed to git)
	gitDiscovered := repositorymocks.NewMockPackageRevision(t)
	gitDiscovered.On("Key").Return(sharedKey)

	// DB-only package (same package still in DB)
	dbOnly := repositorymocks.NewMockPackageRevision(t)
	dbOnly.On("Key").Return(sharedKey)

	result := orchestrateMigration([]repository.PackageRevision{gitDiscovered}, []repository.PackageRevision{dbOnly}, nil)

	// Verify: only 1 entry (duplicate deduplicated)
	assert.Equal(t, 1, len(result.AllPackageRevisions), "should deduplicate same package from both sources")
	assert.Equal(t, 1, result.DiscoveredCount, "discovered count correct")
	assert.Equal(t, 1, result.ValidDBOnlyCount, "DB-only package was valid (before dedup)")
	assert.Equal(t, 0, result.SkippedCount, "no skipped packages")
	assert.Empty(t, result.DBOnly, "a revision also in git is not copied from the DB")
}

// TestFilterValidDraftsEdgeCases tests edge cases in DB-only package filtering (Draft and Proposed)
func TestFilterValidDraftsEdgeCases(t *testing.T) {
	tests := []struct {
		name           string
		workspaceNames []string
		expectedValid  []string
	}{
		{
			name:           "numeric workspace names",
			workspaceNames: []string{"123", "456-789"},
			expectedValid:  []string{"123", "456-789"},
		},
		{
			name:           "boundary length names",
			workspaceNames: []string{"a", "ab", "a-b"},
			expectedValid:  []string{"a", "ab", "a-b"},
		},
		{
			name:           "mixed case rejection",
			workspaceNames: []string{"validName", "UPPERCASE", "MixedCase"},
			expectedValid:  []string{},
		},
		{
			name:           "special chars rejection",
			workspaceNames: []string{"ws@1", "ws#1", "ws$1", "ws%1", "ws&1"},
			expectedValid:  []string{},
		},
		{
			name:           "whitespace rejection",
			workspaceNames: []string{"ws 1", "ws\t1", "ws\n1"},
			expectedValid:  []string{},
		},
		{
			name:           "hyphen edge cases",
			workspaceNames: []string{"-start", "end-", "--middle", "a-b-c-d"},
			expectedValid:  []string{"a-b-c-d"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create mock drafts
			var drafts []repository.PackageRevision
			for i, ws := range tt.workspaceNames {
				mockPR := repositorymocks.NewMockPackageRevision(t)
				mockPR.On("Key").Return(key.PackageRevisionKey{
					PkgKey: key.PackageKey{
						Package: "pkg" + string(rune(i)),
						Path:    "packages/pkg" + string(rune(i)),
					},
					WorkspaceName: ws,
				})
				drafts = append(drafts, mockPR)
			}

			validDrafts := filterValidDraftsLogic(drafts)

			// Extract workspace names from valid drafts
			var validWSNames []string
			for _, valid := range validDrafts {
				validWSNames = append(validWSNames, valid.Key().WorkspaceName)
			}

			assert.ElementsMatch(t, tt.expectedValid, validWSNames, "valid workspace names mismatch")
		})
	}
}

// TestFilterValidProposedPackages tests filtering of Proposed packages (also DB-only)
func TestFilterValidProposedPackages(t *testing.T) {
	tests := []struct {
		name                string
		proposedWSNames     []string // workspace names for proposed packages
		expectedValidCount  int
		expectedFilteredOut int
	}{
		{
			name:                "all valid proposed",
			proposedWSNames:     []string{"qa", "staging-v1", "review"},
			expectedValidCount:  3,
			expectedFilteredOut: 0,
		},
		{
			name:                "all invalid proposed",
			proposedWSNames:     []string{"dev_review", "STAGING.v1", "review@main"},
			expectedValidCount:  0,
			expectedFilteredOut: 3,
		},
		{
			name:                "mixed valid and invalid proposed",
			proposedWSNames:     []string{"qa", "dev_review", "staging-v1", "REVIEW"},
			expectedValidCount:  2,
			expectedFilteredOut: 2,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create mock proposed package revisions
			var proposed []repository.PackageRevision
			for i, ws := range tt.proposedWSNames {
				mockPR := repositorymocks.NewMockPackageRevision(t)
				mockPR.On("Key").Return(key.PackageRevisionKey{
					PkgKey: key.PackageKey{
						Package: "proposed-pkg" + string(rune(i)),
						Path:    "packages/proposed-pkg" + string(rune(i)),
					},
					WorkspaceName: ws,
				})
				proposed = append(proposed, mockPR)
			}

			validProposed := filterValidDraftsLogic(proposed)

			assert.Equal(t, tt.expectedValidCount, len(validProposed), "valid proposed count mismatch")
			assert.Equal(t, tt.expectedFilteredOut, len(proposed)-len(validProposed), "filtered proposed count mismatch")
		})
	}
}

// TestMixedDraftAndProposedPackages tests filtering when both Draft and Proposed packages exist
func TestMixedDraftAndProposedPackages(t *testing.T) {
	tests := []struct {
		name                string
		draftWSNames        []string
		proposedWSNames     []string
		expectedValidCount  int
		expectedFilteredOut int
	}{
		{
			name:                "drafts and proposed mixed valid",
			draftWSNames:        []string{"dev", "feature-x"},
			proposedWSNames:     []string{"staging", "qa"},
			expectedValidCount:  4,
			expectedFilteredOut: 0,
		},
		{
			name:                "drafts valid, proposed invalid",
			draftWSNames:        []string{"dev", "feature-x"},
			proposedWSNames:     []string{"staging_old", "qa.v2"},
			expectedValidCount:  2,
			expectedFilteredOut: 2,
		},
		{
			name:                "drafts invalid, proposed valid",
			draftWSNames:        []string{"dev_old", "feature.main"},
			proposedWSNames:     []string{"staging", "qa"},
			expectedValidCount:  2,
			expectedFilteredOut: 2,
		},
		{
			name:                "both drafts and proposed mixed",
			draftWSNames:        []string{"dev", "dev_old", "feature-x"},
			proposedWSNames:     []string{"staging", "qa.prod", "review"},
			expectedValidCount:  4,
			expectedFilteredOut: 2,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create mock draft package revisions
			var allPkgs []repository.PackageRevision
			for i, ws := range tt.draftWSNames {
				mockPR := repositorymocks.NewMockPackageRevision(t)
				mockPR.On("Key").Return(key.PackageRevisionKey{
					PkgKey: key.PackageKey{
						Package: "draft-pkg" + string(rune(i)),
						Path:    "packages/draft-pkg" + string(rune(i)),
					},
					WorkspaceName: ws,
				})
				allPkgs = append(allPkgs, mockPR)
			}

			// Create mock proposed package revisions
			for i, ws := range tt.proposedWSNames {
				mockPR := repositorymocks.NewMockPackageRevision(t)
				mockPR.On("Key").Return(key.PackageRevisionKey{
					PkgKey: key.PackageKey{
						Package: "proposed-pkg" + string(rune(i)),
						Path:    "packages/proposed-pkg" + string(rune(i)),
					},
					WorkspaceName: ws,
				})
				allPkgs = append(allPkgs, mockPR)
			}

			validPkgs := filterValidDraftsLogic(allPkgs)

			assert.Equal(t, tt.expectedValidCount, len(validPkgs), "valid package count mismatch")
			assert.Equal(t, tt.expectedFilteredOut, len(allPkgs)-len(validPkgs), "filtered package count mismatch")
		})
	}
}

// TestCombinePackages tests the combining logic with deduplication
func TestCombinePackages(t *testing.T) {
	tests := []struct {
		name           string
		discoveredLen  int
		validDBOnlyLen int
		expectTotal    int
	}{
		{"empty both", 0, 0, 0},
		{"only discovered", 3, 0, 3},
		{"only valid DB-only", 0, 2, 2},
		{"both non-overlapping", 2, 3, 5},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create mock packages with distinct keys
			var discovered []repository.PackageRevision
			var validDBOnly []repository.PackageRevision

			// Create discovered packages with distinct keys
			for i := 0; i < tt.discoveredLen; i++ {
				mock := repositorymocks.NewMockPackageRevision(t)
				key := key.PackageRevisionKey{
					PkgKey: key.PackageKey{
						RepoKey: key.RepositoryKey{Name: "repo", Namespace: "ns"},
						Package: fmt.Sprintf("discovered-%d", i),
						Path:    "path",
					},
					WorkspaceName: "ws",
				}
				mock.On("Key").Return(key)
				discovered = append(discovered, mock)
			}

			// Create DB-only packages with distinct keys (no overlap)
			for i := 0; i < tt.validDBOnlyLen; i++ {
				mock := repositorymocks.NewMockPackageRevision(t)
				key := key.PackageRevisionKey{
					PkgKey: key.PackageKey{
						RepoKey: key.RepositoryKey{Name: "repo", Namespace: "ns"},
						Package: fmt.Sprintf("dbonly-%d", i),
						Path:    "path",
					},
					WorkspaceName: "ws",
				}
				mock.On("Key").Return(key)
				validDBOnly = append(validDBOnly, mock)
			}

			result := combinePackages(discovered, validDBOnly)
			assert.Equal(t, tt.expectTotal, len(result), "combined count mismatch")
		})
	}
}

func TestCombinePackagesDetectsDuplicatesWhenPushDraftsToGitEnabled(t *testing.T) {
	// Create a package key representing a Draft pushed to git
	draftKey := key.PackageRevisionKey{
		PkgKey: key.PackageKey{
			RepoKey: key.RepositoryKey{
				Name:      "test-repo",
				Namespace: "default",
			},
			Package: "my-pkg",
			Path:    "packages/my-pkg",
		},
		WorkspaceName: "dev",
		Revision:      1,
	}

	// Mock: Git-backed draft (from ListPackageRevisions with no filter when pushDraftsToGit=true)
	gitBackedDraft := repositorymocks.NewMockPackageRevision(t)
	gitBackedDraft.On("Key").Return(draftKey)

	// Mock: DB-only draft (from discoverV1Alpha1Revisions)
	dbOnlyDraft := repositorymocks.NewMockPackageRevision(t)
	dbOnlyDraft.On("Key").Return(draftKey)

	// Simulate migration flow when pushDraftsToGit=true
	discovered := []repository.PackageRevision{gitBackedDraft} // Git-backed, includes drafts
	validDBOnly := []repository.PackageRevision{dbOnlyDraft}   // DB discovery

	combined := combinePackages(discovered, validDBOnly)

	// ISSUE PROOF: combined list contains duplicates
	assert.Equal(t, 1, len(combined),
		"After fix: combinePackages should deduplicate packages with same Key")

	// Verify the remaining entry is from discovered list
	assert.Equal(t, combined[0].Key(), draftKey,
		"Combined list should contain the package")
}

// migrationTestRepo is a minimal git repo spec whose key resolves for DB filtering.
func migrationTestRepo() *configapi.Repository {
	return &configapi.Repository{
		ObjectMeta: metav1.ObjectMeta{Name: "repo", Namespace: "ns"},
		Spec: configapi.RepositorySpec{
			Type: configapi.RepositoryTypeGit,
			Git:  &configapi.GitRepository{Repo: "http://example.com/repo.git"},
		},
	}
}

// TestDiscoverV1Alpha1Revisions checks one DB query yields the DB-only revisions and every revision's metadata.
func TestDiscoverV1Alpha1Revisions(t *testing.T) {
	ctx := context.Background()

	rev := func(ws string, lc porchapi.PackageRevisionLifecycle, labels map[string]string) *fakePackageRevision {
		pr := newFakePkgRev("pkg", ws, porchv1alpha2.PackageRevisionLifecycle(lc))
		pr.meta = metav1.ObjectMeta{Labels: labels}
		return pr
	}
	published := rev("v1", porchapi.PackageRevisionLifecyclePublished, map[string]string{"team": "net"})
	revs := []repository.PackageRevision{
		published,
		rev("v2", porchapi.PackageRevisionLifecycleDraft, nil),
		rev("v3", porchapi.PackageRevisionLifecycleProposed, nil),
		rev("v4", porchapi.PackageRevisionLifecycleDeletionProposed, nil),
	}

	mockCache := cachetypes.NewMockCache(t)
	mockCache.On("ListPackageRevisions", ctx, mock.MatchedBy(func(f repository.ListPackageRevisionFilter) bool {
		return len(f.Lifecycles) == 0 && f.Key.RKey().Name == "repo" && f.Key.RKey().Namespace == "ns"
	})).Return(revs, nil).Once()

	r := &RepositoryReconciler{Cache: mockCache}
	result, err := r.discoverV1Alpha1Revisions(ctx, migrationTestRepo())

	require.NoError(t, err)
	assert.Len(t, result.DBOnly, 3, "Draft, Proposed and DeletionProposed are DB-only")
	assert.Len(t, result.Meta, 4, "metadata of every revision")
	assert.Equal(t, "net", result.Meta[published.KubeObjectName()].Labels["team"])
}

// TestDiscoverV1Alpha1RevisionsError tests error handling
func TestDiscoverV1Alpha1RevisionsError(t *testing.T) {
	ctx := context.Background()

	mockCache := cachetypes.NewMockCache(t)
	mockCache.On("ListPackageRevisions", ctx, mock.Anything).Return(nil, fmt.Errorf("db error"))

	r := &RepositoryReconciler{Cache: mockCache}
	result, err := r.discoverV1Alpha1Revisions(ctx, migrationTestRepo())

	assert.Error(t, err)
	assert.Nil(t, result.DBOnly)
	assert.Nil(t, result.Meta)
}

// TestOrchestrateMigrationFiltersDiscoveredPackages tests that discovered packages are also filtered
// for valid workspace names (fix for r4262318055: validation bypass).
func TestOrchestrateMigrationFiltersDiscoveredPackages(t *testing.T) {
	// Create discovered packages with mix of valid and invalid workspaces
	var discovered []repository.PackageRevision
	validDiscoveredWSNames := []string{"ws-valid", "prod"}
	invalidDiscoveredWSNames := []string{"ws_invalid", "WS.bad", strings.Repeat("x", 64)} // exceeds 63 chars

	for i, ws := range validDiscoveredWSNames {
		mock := repositorymocks.NewMockPackageRevision(t)
		mock.On("Key").Return(key.PackageRevisionKey{
			WorkspaceName: ws,
			PkgKey: key.PackageKey{
				Package: fmt.Sprintf("valid-discovered-%d", i),
			},
		})
		discovered = append(discovered, mock)
	}

	for i, ws := range invalidDiscoveredWSNames {
		mock := repositorymocks.NewMockPackageRevision(t)
		mock.On("Key").Return(key.PackageRevisionKey{
			WorkspaceName: ws,
			PkgKey: key.PackageKey{
				Package: fmt.Sprintf("invalid-discovered-%d", i),
			},
		})
		discovered = append(discovered, mock)
	}

	// Create valid DB-only packages
	var dbOnly []repository.PackageRevision
	mock := repositorymocks.NewMockPackageRevision(t)
	mock.On("Key").Return(key.PackageRevisionKey{
		WorkspaceName: "db-valid",
		PkgKey: key.PackageKey{
			Package: "db-pkg",
		},
	})
	dbOnly = append(dbOnly, mock)

	// Call orchestrateMigration
	result := orchestrateMigration(discovered, dbOnly, nil)

	// Verify: 2 valid discovered + 1 valid DB-only = 3 total
	// 3 invalid discovered should be skipped
	assert.Equal(t, 3, len(result.AllPackageRevisions), "should combine valid discovered + valid DB-only")
	assert.Equal(t, 2, result.DiscoveredCount, "should report valid discovered count (2, not 5)")
	assert.Equal(t, 1, result.ValidDBOnlyCount, "should report valid DB-only count")
	assert.Equal(t, 3, result.SkippedCount, "should report 3 invalid discovered packages skipped")
	assert.NoError(t, result.DBDiscoveryErr, "no error expected")
}

func repoWithAnnotation(value string) *configapi.Repository {
	repo := &configapi.Repository{ObjectMeta: metav1.ObjectMeta{Name: "repo", Namespace: "ns"}}
	if value != "" {
		repo.Annotations = map[string]string{configapi.AnnotationKeyV1Alpha2Migration: value}
	}
	return repo
}

func TestV1Alpha2Unavailable(t *testing.T) {
	enabled := configapi.AnnotationValueMigrationEnabled

	tests := []struct {
		name       string
		repo       *configapi.Repository
		createCRDs bool
		cacheType  string
		wantErr    string // substring; empty means no error
	}{
		// Repositories that are not annotated must never be affected, whatever the config.
		{name: "nil repository", repo: nil},
		{name: "no annotation, nothing enabled", repo: repoWithAnnotation(""), cacheType: "CR"},
		{name: "annotation not enabled", repo: repoWithAnnotation("false"), cacheType: "CR"},
		{name: "no annotation, v1alpha2 enabled", repo: repoWithAnnotation(""), createCRDs: true, cacheType: "DB"},

		// Annotated: both the flag and the DB cache are needed.
		{name: "annotated, flag off", repo: repoWithAnnotation(enabled), cacheType: "DB", wantErr: "create-v1alpha2-rpkg is false"},
		{name: "annotated, flag off and CR cache reports the flag", repo: repoWithAnnotation(enabled), cacheType: "CR", wantErr: "create-v1alpha2-rpkg is false"},
		{name: "annotated, CR cache", repo: repoWithAnnotation(enabled), createCRDs: true, cacheType: "CR", wantErr: `cache-type=DB, but it is "CR"`},
		{name: "annotated, cache type unset", repo: repoWithAnnotation(enabled), createCRDs: true, wantErr: "cache-type=DB"},
		{name: "annotated, fully configured", repo: repoWithAnnotation(enabled), createCRDs: true, cacheType: "DB"},
		{name: "annotated, cache type is case insensitive", repo: repoWithAnnotation(enabled), createCRDs: true, cacheType: "db"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &RepositoryReconciler{Cfg: configtypes.RepositoryController{CreateV1Alpha2Rpkg: tt.createCRDs, CacheType: tt.cacheType}}

			err := r.v1alpha2Unavailable(tt.repo)

			if tt.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.ErrorIs(t, err, errV1Alpha2Unavailable)
			assert.ErrorContains(t, err, tt.wantErr)
			assert.ErrorContains(t, err, configapi.AnnotationKeyV1Alpha2Migration, "the message names the annotation to remove")
		})
	}
}

// A misconfigured v1alpha2 repository must fail before anything is opened or written.
func TestSyncRepository_V1Alpha2UnavailableDoesNotTouchTheCache(t *testing.T) {
	mockCache := cachetypes.NewMockCache(t) // no expectations: any call fails the test
	r := &RepositoryReconciler{Cache: mockCache, Cfg: configtypes.RepositoryController{CacheType: "DB"}}

	count, hash, pkgRevSync, err := r.syncRepository(context.Background(), repoWithAnnotation(configapi.AnnotationValueMigrationEnabled))

	require.ErrorIs(t, err, errV1Alpha2Unavailable)
	assert.Zero(t, count)
	assert.Empty(t, hash)
	assert.Equal(t, pkgRevSyncConditionUpdate{}, pkgRevSync, "the PackageRevisionSyncComplete condition is left unchanged")
}

// The failure is reported as an error status with a long retry, not a tight loop.
func TestHandleSync_V1Alpha2UnavailableIsReportedWithLongRetry(t *testing.T) {
	r := &RepositoryReconciler{Cfg: configtypes.RepositoryController{CacheType: "DB"}}
	s := &Sync{reconciler: r}

	before := time.Now()
	result := s.HandleSync(context.Background(), repoWithAnnotation(configapi.AnnotationValueMigrationEnabled))

	assert.Equal(t, RepositoryStatusError, result.Status)
	require.ErrorIs(t, result.Error, errV1Alpha2Unavailable)
	require.NotNil(t, result.NextSyncTime)
	assert.GreaterOrEqual(t, result.NextSyncTime.Sub(before), 10*time.Minute)
}

func dbOnlyRevision(t *testing.T, pkg string, lifecycle porchapi.PackageRevisionLifecycle, resources map[string]string) (*repositorymocks.MockPackageRevision, key.PackageRevisionKey) {
	prKey := key.PackageRevisionKey{
		PkgKey:        key.PackageKey{RepoKey: key.RepositoryKey{Name: "repo", Namespace: "ns"}, Package: pkg},
		WorkspaceName: "ws1",
	}
	pr := repositorymocks.NewMockPackageRevision(t)
	pr.EXPECT().Key().Return(prKey).Maybe()
	pr.EXPECT().KubeObjectName().Return(key.ComposePkgRevObjName(prKey)).Maybe()
	pr.EXPECT().GetMeta().Return(metav1.ObjectMeta{}).Maybe()
	pr.EXPECT().Lifecycle(mock.Anything).Return(lifecycle)
	if resources != nil {
		pr.EXPECT().GetResources(mock.Anything).Return(&porchapi.PackageRevisionResources{
			Spec: porchapi.PackageRevisionResourcesSpec{Resources: resources},
		}, nil)
	}
	return pr, prKey
}

func TestSeedPRRStoreCopiesDBOnlyRevisionsAsStoreOnly(t *testing.T) {
	draft, draftKey := dbOnlyRevision(t, "draft", porchapi.PackageRevisionLifecycleDraft, map[string]string{"Kptfile": "d"})
	proposed, proposedKey := dbOnlyRevision(t, "proposed", porchapi.PackageRevisionLifecycleProposed, map[string]string{"Kptfile": "p"})
	stored, storedKey := dbOnlyRevision(t, "stored", porchapi.PackageRevisionLifecycleDraft, map[string]string{"Kptfile": "s"})

	store := mockprrstore.NewMockPRRStore(t)
	store.EXPECT().WriteResourcesAsIfUnchanged(mock.Anything, draftKey, map[string]string{"Kptfile": "d"}, prrstore.StoreOnlyDraft, "").Return("v1", false, nil)
	store.EXPECT().WriteResourcesAsIfUnchanged(mock.Anything, proposedKey, map[string]string{"Kptfile": "p"}, prrstore.StoreOnlyProposed, "").Return("v1", false, nil)
	// Already in the store: the stored content is kept.
	store.EXPECT().WriteResourcesAsIfUnchanged(mock.Anything, storedKey, map[string]string{"Kptfile": "s"}, prrstore.StoreOnlyDraft, "").Return("", true, nil)

	r := &RepositoryReconciler{PRRStore: store}
	require.NoError(t, r.seedPRRStore(context.Background(), []repository.PackageRevision{draft, proposed, stored}))
}

func TestSeedPRRStoreReportsFailuresAfterTryingEveryRevision(t *testing.T) {
	unreadable, _ := dbOnlyRevision(t, "unreadable", porchapi.PackageRevisionLifecycleDraft, nil)
	unreadable.EXPECT().GetResources(mock.Anything).Return(nil, fmt.Errorf("db read failed"))
	unwritable, unwritableKey := dbOnlyRevision(t, "unwritable", porchapi.PackageRevisionLifecycleDraft, map[string]string{"Kptfile": "u"})
	ok, okKey := dbOnlyRevision(t, "ok", porchapi.PackageRevisionLifecycleProposed, map[string]string{"Kptfile": "o"})

	store := mockprrstore.NewMockPRRStore(t)
	store.EXPECT().WriteResourcesAsIfUnchanged(mock.Anything, unwritableKey, mock.Anything, prrstore.StoreOnlyDraft, "").Return("", false, fmt.Errorf("pool exhausted"))
	store.EXPECT().WriteResourcesAsIfUnchanged(mock.Anything, okKey, mock.Anything, prrstore.StoreOnlyProposed, "").Return("v1", false, nil)

	r := &RepositoryReconciler{PRRStore: store}
	err := r.seedPRRStore(context.Background(), []repository.PackageRevision{unreadable, unwritable, ok})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "db read failed")
	assert.Contains(t, err.Error(), "pool exhausted")
}

func TestSeedPRRStoreWithoutStore(t *testing.T) {
	r := &RepositoryReconciler{}
	assert.NoError(t, r.seedPRRStore(context.Background(), nil), "nothing to copy needs no store")

	draft, _ := dbOnlyRevision(t, "draft", porchapi.PackageRevisionLifecycleDraft, nil)
	draft.EXPECT().Lifecycle(mock.Anything).Unset()
	assert.Error(t, r.seedPRRStore(context.Background(), []repository.PackageRevision{draft}))
}

// syncV1Alpha2MigrationWithStoreWrite runs a migration sync for one DB-only draft whose
// PRRStore write returns writeErr, and reports whether the CRD sync ran.
func syncV1Alpha2MigrationWithStoreWrite(t *testing.T, writeErr error) bool {
	ctx := context.Background()
	draft, draftKey := dbOnlyRevision(t, "draft", porchapi.PackageRevisionLifecycleDraft, map[string]string{"Kptfile": "d"})
	mockCache := cachetypes.NewMockCache(t)
	mockCache.EXPECT().ListPackageRevisions(ctx, mock.Anything).Return([]repository.PackageRevision{draft}, nil)

	store := mockprrstore.NewMockPRRStore(t)
	store.EXPECT().WriteResourcesAsIfUnchanged(mock.Anything, draftKey, mock.Anything, prrstore.StoreOnlyDraft, "").Return("v1", false, writeErr)

	synced := false
	c := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
			synced = true
			return fmt.Errorf("stop after the sync started")
		},
	}).Build()

	r := &RepositoryReconciler{Client: c, Cache: mockCache, PRRStore: store}
	r.syncV1Alpha2Migration(ctx, migrationTestRepo(), nil)
	return synced
}

// A CRD must never point at content the PRRStore does not hold, and a failed round must
// not run the stale-CRD cleanup either; the next sync retries.
func TestSyncV1Alpha2MigrationAbortsWhenCopyFails(t *testing.T) {
	assert.False(t, syncV1Alpha2MigrationWithStoreWrite(t, fmt.Errorf("pool exhausted")), "no CRD sync after a failed copy")
	assert.True(t, syncV1Alpha2MigrationWithStoreWrite(t, nil), "CRDs are synced once the copy succeeds")
}

// DeletionProposed is held only in the v1alpha1 DB; git lists the revision as Published.
func TestApplyDeletionProposedMarksGitRevision(t *testing.T) {
	ctx := context.Background()
	gitDoomed, doomedKey := dbOnlyRevision(t, "doomed", porchapi.PackageRevisionLifecyclePublished, nil)
	gitKept, _ := dbOnlyRevision(t, "kept", porchapi.PackageRevisionLifecyclePublished, nil)
	dbDoomed := repositorymocks.NewMockPackageRevision(t)
	dbDoomed.EXPECT().Key().Return(doomedKey)
	dbDoomed.EXPECT().Lifecycle(mock.Anything).Return(porchapi.PackageRevisionLifecycleDeletionProposed)
	dbDraft, _ := dbOnlyRevision(t, "draft", porchapi.PackageRevisionLifecycleDraft, nil)

	discovered, dbOnly := applyDeletionProposed(ctx,
		[]repository.PackageRevision{gitDoomed, gitKept}, []repository.PackageRevision{dbDoomed, dbDraft})

	require.Len(t, discovered, 2)
	assert.Equal(t, porchapi.PackageRevisionLifecycleDeletionProposed, discovered[0].Lifecycle(ctx))
	assert.Equal(t, doomedKey, discovered[0].Key(), "everything but the lifecycle comes from git")
	assert.Equal(t, porchapi.PackageRevisionLifecyclePublished, discovered[1].Lifecycle(ctx))
	assert.Equal(t, []repository.PackageRevision{dbDraft}, dbOnly, "DeletionProposed revisions are not copied to the PRRStore")
}

func TestApplyDeletionProposedWithoutGitCounterpartIsDropped(t *testing.T) {
	ctx := context.Background()
	dbDoomed, _ := dbOnlyRevision(t, "doomed", porchapi.PackageRevisionLifecycleDeletionProposed, nil)

	discovered, dbOnly := applyDeletionProposed(ctx, nil, []repository.PackageRevision{dbDoomed})

	assert.Empty(t, discovered)
	assert.Empty(t, dbOnly)
}

func TestV1alpha1UserMetadata(t *testing.T) {
	tests := []struct {
		name            string
		meta            metav1.ObjectMeta
		wantLabels      map[string]string
		wantAnnotations map[string]string
	}{
		{
			name:            "empty metadata",
			meta:            metav1.ObjectMeta{},
			wantLabels:      map[string]string{},
			wantAnnotations: map[string]string{},
		},
		{
			name: "excludes system labels and porch annotations",
			meta: metav1.ObjectMeta{
				Labels: map[string]string{
					porchv1alpha2.RepositoryLabelKey:       "my-repo",
					porchv1alpha2.LatestPackageRevisionKey: "true",
					"team":                                 "networking",
					"env":                                  "staging",
				},
				Annotations: map[string]string{
					"porch.kpt.dev/render-request": "123",
					"contact":                      "team-net@example.com",
				},
			},
			wantLabels:      map[string]string{"team": "networking", "env": "staging"},
			wantAnnotations: map[string]string{"contact": "team-net@example.com"},
		},
		{
			name: "only system metadata yields empty maps",
			meta: metav1.ObjectMeta{
				Labels:      map[string]string{porchv1alpha2.RepositoryLabelKey: "my-repo"},
				Annotations: map[string]string{"porch.kpt.dev/render-request": "123"},
			},
			wantLabels:      map[string]string{},
			wantAnnotations: map[string]string{},
		},
		{
			name: "only user metadata is kept unchanged",
			meta: metav1.ObjectMeta{
				Labels:      map[string]string{"team": "networking"},
				Annotations: map[string]string{"contact": "a@example.com"},
			},
			wantLabels:      map[string]string{"team": "networking"},
			wantAnnotations: map[string]string{"contact": "a@example.com"},
		},
		{
			name: "porch annotation prefix is matched exactly, not as a substring",
			meta: metav1.ObjectMeta{
				Annotations: map[string]string{
					"porch.kpt.dev/x":             "drop",
					"example.com/porch.kpt.dev/x": "keep",
					"porch.kpt.dev":               "keep-no-slash",
				},
			},
			wantLabels: map[string]string{},
			wantAnnotations: map[string]string{
				"example.com/porch.kpt.dev/x": "keep",
				"porch.kpt.dev":               "keep-no-slash",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			labels, annos := v1alpha1UserMetadata(tt.meta)
			assert.Equal(t, tt.wantLabels, labels)
			assert.Equal(t, tt.wantAnnotations, annos)
		})
	}
}

// TestV1alpha1UserMetadataFeedsMergeMetadata checks that the empty maps returned for no user
// metadata still merge to nil, since mergeMetadata tests len() rather than nil.
func TestV1alpha1UserMetadataFeedsMergeMetadata(t *testing.T) {
	labels, annos := v1alpha1UserMetadata(metav1.ObjectMeta{})
	assert.Nil(t, mergeMetadata(nil, labels))
	assert.Nil(t, mergeMetadata(nil, annos))

	labels, _ = v1alpha1UserMetadata(metav1.ObjectMeta{Labels: map[string]string{"shared": "v1", "only-v1": "x"}})
	merged := mergeMetadata(map[string]string{"shared": "git"}, labels)
	assert.Equal(t, map[string]string{"shared": "git", "only-v1": "x"}, merged)
}
