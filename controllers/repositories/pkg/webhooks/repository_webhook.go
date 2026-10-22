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

package webhooks

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"

	configapi "github.com/kptdev/porch/api/porchconfig/v1alpha1"
	admissionv1 "k8s.io/api/admission/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// RepositoryValidator validates config.porch.kpt.dev/v1alpha1 Repository CRDs.
// It enforces cross-resource conflict detection that CEL cannot perform:
// - Duplicate git location (URL + branch + directory) in the same namespace
// - Root directory conflicts with subdirectories
// - Nested directory conflicts
type RepositoryValidator struct {
	client      client.Reader
	createCheck func(*configapi.Repository) error
}

// RepositoryValidatorOption configures a RepositoryValidator.
type RepositoryValidatorOption func(*RepositoryValidator)

// WithCreateCheck makes the validator refuse a Repository CREATE when check returns an
// error. UPDATE is deliberately not checked: the controller updates Repository specs
// itself, and refusing those would block maintenance of an existing repository.
func WithCreateCheck(check func(*configapi.Repository) error) RepositoryValidatorOption {
	return func(v *RepositoryValidator) { v.createCheck = check }
}

// NewRepositoryValidator creates a new RepositoryValidator.
func NewRepositoryValidator(client client.Reader, opts ...RepositoryValidatorOption) *RepositoryValidator {
	v := &RepositoryValidator{client: client}
	for _, opt := range opts {
		opt(v)
	}
	return v
}

// Handle implements the admission.Handler interface for webhook registration.
func (v *RepositoryValidator) Handle(ctx context.Context, req admission.Request) admission.Response {
	switch req.Operation {
	case admissionv1.Create, admissionv1.Update:
		return v.handleCreateOrUpdate(ctx, req)
	case admissionv1.Delete:
		return v.handleDelete(ctx, req)
	default:
		return admission.Allowed("")
	}
}

// handleDelete allows all DELETE operations without validation.
// No conflict detection is needed for deletes.
func (v *RepositoryValidator) handleDelete(_ context.Context, req admission.Request) admission.Response {
	log.Log.V(3).Info("repository deletion validated",
		"namespace", req.Namespace, "name", req.Name)
	return admission.Allowed("Repository deletion validated successfully")
}

// handleCreateOrUpdate validates CREATE and UPDATE operations for repository conflicts.
func (v *RepositoryValidator) handleCreateOrUpdate(ctx context.Context, req admission.Request) admission.Response {
	logger := log.FromContext(ctx)

	if len(req.Object.Raw) == 0 {
		return admission.Errored(http.StatusBadRequest, fmt.Errorf("request object is empty"))
	}

	var attempted configapi.Repository
	if err := json.Unmarshal(req.Object.Raw, &attempted); err != nil {
		return admission.Errored(http.StatusBadRequest,
			fmt.Errorf("failed to unmarshal repository: %w", err))
	}

	if req.Operation == admissionv1.Create && v.createCheck != nil {
		if err := v.createCheck(&attempted); err != nil {
			logger.Info("repository creation refused", "namespace", attempted.Namespace, "name", attempted.Name, "reason", err.Error())
			return admission.Denied(err.Error())
		}
	}

	// NOTE: Immutability checks (URL, branch, directory) are handled by CEL validation in the CRD.
	// This webhook only performs complex cross-resource conflict detection that CEL cannot do.

	// Only Git repositories need conflict detection (OCI repos don't have the same multi-namespace issues)
	if attempted.Spec.Git == nil {
		logger.V(3).Info("repository is OCI type, skipping conflict check",
			"namespace", attempted.Namespace, "name", attempted.Name)
		return admission.Allowed("OCI repositories do not require conflict detection")
	}

	conflict, err := v.findConflict(ctx, &attempted)
	if err != nil {
		logger.Error(err, "failed to list repositories for conflict check")
		return admission.Errored(http.StatusInternalServerError,
			fmt.Errorf("could not list repositories: %w", err))
	}
	if conflict != nil {
		logger.Info("repository conflict detected",
			"attempted", fmt.Sprintf("%s/%s", attempted.Namespace, attempted.Name),
			"conflictsWith", fmt.Sprintf("%s/%s", conflict.Namespace, conflict.Name))
		return admission.Denied(
			fmt.Sprintf("Repository conflict with existing repository: %s/%s",
				conflict.Namespace, conflict.Name))
	}

	logger.V(3).Info("repository validation passed",
		"namespace", attempted.Namespace, "name", attempted.Name)
	return admission.Allowed("Repository validated successfully")
}

// repositoryListPageSize is the page size used when the webhook has to list every
// Repository. It matches the common server-side default page cap, so a server that
// truncates unpaginated lists still returns a continue token we can follow.
const repositoryListPageSize = 500

// findConflict returns the first existing Repository that conflicts with attempted,
// or nil if there is none.
//
// It first asks for repositories matching the git repo and branch through field
// selectors (served by the Repository CRD's selectableFields). If the server does
// not support those selectors, it pages through ALL repositories and filters
// in-memory. Pagination matters here: an unpaginated list can be silently
// truncated by the server's page cap, which would let a duplicate go unnoticed.
func (v *RepositoryValidator) findConflict(ctx context.Context, attempted *configapi.Repository) (*configapi.Repository, error) {
	logger := log.FromContext(ctx)

	var repoList configapi.RepositoryList
	err := v.client.List(ctx, &repoList, client.MatchingFields{
		"spec.git.repo":   attempted.Spec.Git.Repo,
		"spec.git.branch": attempted.Spec.Git.Branch,
	})
	if err == nil {
		return firstConflict(repoList.Items, attempted), nil
	}
	if !strings.Contains(err.Error(), "field label not supported") {
		return nil, err
	}

	logger.V(3).Info("field selectors not supported, paging through all repositories")
	continueToken := ""
	for {
		var page configapi.RepositoryList
		if err := v.client.List(ctx, &page,
			client.Limit(repositoryListPageSize), client.Continue(continueToken)); err != nil {
			return nil, err
		}
		if conflict := firstConflict(page.Items, attempted); conflict != nil {
			return conflict, nil
		}
		continueToken = page.Continue
		if continueToken == "" {
			return nil, nil
		}
	}
}

// firstConflict returns the first item in items that conflicts with attempted,
// skipping attempted itself (same namespace and name).
func firstConflict(items []configapi.Repository, attempted *configapi.Repository) *configapi.Repository {
	for i := range items {
		existing := &items[i]
		if existing.Name == attempted.Name && existing.Namespace == attempted.Namespace {
			continue
		}
		if IsConflict(existing, attempted) {
			return existing
		}
	}
	return nil
}

// IsConflict checks whether two repositories conflict based on their git location.
// Conflict rules:
//  1. Same URL, branch, and directory in the same namespace
//  2. Root directory conflicts with any subdirectory under the same URL and branch
//  3. Nested directory conflicts (one path is a prefix of another)
//
// Returns false if either repository doesn't have a Git spec (no conflict possible).
func IsConflict(existing, attempted *configapi.Repository) bool {
	// Only Git repositories can conflict with each other
	if existing.Spec.Git == nil || attempted.Spec.Git == nil {
		return false
	}

	// URLs are compared exactly. Each distinct URL gets its own git cache directory,
	// so URLs that only look alike (for example .../a/b.git and .../a-b.git) are
	// different repositories and do not conflict. This also matches the exact-match
	// field selector used to find candidates.
	existingURL := existing.Spec.Git.Repo
	attemptedURL := attempted.Spec.Git.Repo

	existingDir := strings.Trim(existing.Spec.Git.Directory, "/")
	attemptedDir := strings.Trim(attempted.Spec.Git.Directory, "/")

	// Branch defaults to "main" via CRD default, so no need to handle empty values
	existingBranch := existing.Spec.Git.Branch
	attemptedBranch := attempted.Spec.Git.Branch

	// Different URL or branch → no conflict possible
	if existingURL != attemptedURL || existingBranch != attemptedBranch {
		return false
	}

	// Rule 1: Same URL, branch and directory in same namespace → conflict
	if existingDir == attemptedDir && existing.Namespace == attempted.Namespace {
		return true
	}

	// Rule 2: Root directory conflicts with any other directory
	if (existingDir == "" && attemptedDir != "") || (existingDir != "" && attemptedDir == "") {
		return true
	}

	// Rule 3: Nested directory conflicts
	if IsNestedConflict(existingDir, attemptedDir) {
		return true
	}

	return false
}

// IsNestedConflict checks if one directory path is nested within the other.
func IsNestedConflict(a, b string) bool {
	relAtoB, err1 := filepath.Rel(a, b)
	relBtoA, err2 := filepath.Rel(b, a)

	if err1 == nil && !strings.HasPrefix(relAtoB, "../") && relAtoB != "." {
		return true // b is nested within a
	}
	if err2 == nil && !strings.HasPrefix(relBtoA, "../") && relBtoA != "." {
		return true // a is nested within b
	}

	return false
}
