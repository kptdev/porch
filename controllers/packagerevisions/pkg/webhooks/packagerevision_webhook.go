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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/kptdev/porch/api/porch/v1alpha2"
	configapi "github.com/kptdev/porch/api/porchconfig/v1alpha1"
	apiutil "github.com/kptdev/porch/api/util"
	configtypes "github.com/kptdev/porch/config/types"
	"github.com/kptdev/porch/pkg/lifecycle"
	admissionv1 "k8s.io/api/admission/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
	"sigs.k8s.io/kustomize/kyaml/yaml"
)

// PackageRevisionValidator validates v1alpha2 PackageRevision CRDs.
// It enforces all CREATE, UPDATE, and DELETE validation rules per the spec.
type PackageRevisionValidator struct {
	client          client.Reader
	lifecyclePolicy configtypes.LifecycleOptions

	// controllerUsername is the user exempt from the spec.packageMetadata Draft-only rule,
	// because the controllers mirror the Kptfile into the CR. Empty means nobody is exempt.
	controllerUsername string
}

// NewPackageRevisionValidator creates a new PackageRevisionValidator.
func NewPackageRevisionValidator(client client.Reader, policy configtypes.LifecycleOptions) *PackageRevisionValidator {
	return &PackageRevisionValidator{client: client, lifecyclePolicy: policy}
}

// WithControllerUsername sets the user allowed to change spec.packageMetadata on non-Draft packages.
func (v *PackageRevisionValidator) WithControllerUsername(username string) *PackageRevisionValidator {
	v.controllerUsername = username
	return v
}

// ValidateCreate validates creation of a PackageRevision.
// Repo-discovered packages (Source == nil) can have any lifecycle (determined from git refs).
// User-created packages (Source != nil) must have Draft lifecycle on CREATE.
func (v *PackageRevisionValidator) ValidateCreate(ctx context.Context, obj *v1alpha2.PackageRevision) (admission.Warnings, error) {
	// Subpackage operations are invalid on creates.
	if obj.Spec.SubpackageOperation != nil {
		return nil, fmt.Errorf("subpackage operations are not allowed at creation")
	}

	// Names must follow the v1alpha1 rules: they form the object name, the DB key and the Git refs.
	if err := validatePackageAndWorkspaceNames(obj); err != nil {
		return nil, fmt.Errorf("name validation failed: %w", err)
	}

	// Distinguish between repo-discovered and user-created packages
	isRepoDiscovered := obj.Spec.Source == nil

	if isRepoDiscovered {
		// Repo-discovered packages: lifecycle is determined from git (Draft/Proposed/Published/DeletionProposed)
		// Only validate repository and workspace, not lifecycle values
		if err := v.validateRepositoryAnnotation(ctx, obj); err != nil {
			return nil, fmt.Errorf("repository validation failed: %w", err)
		}
		if err := v.validateWorkspaceUniqueness(ctx, obj); err != nil {
			return nil, fmt.Errorf("workspace uniqueness check failed: %w", err)
		}
		return nil, nil
	}

	// User-created packages: enforce lifecycle and source validation
	lifecycle := obj.Spec.Lifecycle
	if lifecycle == "" {
		return nil, fmt.Errorf("lifecycle is required on creation")
	}

	// User-created packages must start as Draft: source, metadata sync and render are Draft-only,
	// so a package created as Proposed could be approved without ever being built.
	if lifecycle != v1alpha2.PackageRevisionLifecycleDraft {
		return nil, fmt.Errorf("lifecycle must be Draft on creation, got %s; create a Draft, then propose it", lifecycle)
	}

	// Source reference existence (CopyFrom/CloneFrom/Upgrade targets) is validated at reconcile,
	// not admission. This follows standard K8s patterns (eventual consistency, transient races)
	// and surfaces errors via status.conditions.

	// Validate repository annotation
	if err := v.validateRepositoryAnnotation(ctx, obj); err != nil {
		return nil, fmt.Errorf("repository validation failed: %w", err)
	}

	// Validate workspace uniqueness
	if err := v.validateWorkspaceUniqueness(ctx, obj); err != nil {
		return nil, fmt.Errorf("workspace uniqueness check failed: %w", err)
	}

	return nil, nil
}

// validatePackageAndWorkspaceNames mirrors the v1alpha1 rules: the workspace is an RFC 1123 label.
// User creates check the package like strategy.go does (slashes removed, one 63-character label);
// repo-discovered ones check path and basename separately like the Git layer, so valid nested packages stay creatable.
func validatePackageAndWorkspaceNames(obj *v1alpha2.PackageRevision) error {
	pkg := obj.Spec.PackageName
	var pkgErr error
	if obj.Spec.Source != nil {
		pkgErr = apiutil.ValidateDirectoryName(pkg, true)
	} else {
		pkgErr = validateDiscoveredPackageName(pkg)
	}
	if pkgErr != nil {
		return fmt.Errorf("spec.packageName %q is invalid: %w", pkg, pkgErr)
	}
	if err := apiutil.ValidateK8SName(obj.Spec.WorkspaceName); err != nil {
		return fmt.Errorf("spec.workspaceName %q is invalid: %w", obj.Spec.WorkspaceName, err)
	}
	return nil
}

// validateDiscoveredPackageName checks the path and the basename of a package name separately.
func validateDiscoveredPackageName(pkg string) error {
	if strings.Contains(pkg, "//") {
		return errors.New("consecutive '/' characters are not allowed")
	}
	path, base := "", pkg
	if i := strings.LastIndex(pkg, "/"); i >= 0 {
		path, base = pkg[:i], pkg[i+1:]
	}
	if err := apiutil.ValidateDirectoryName(path, false); err != nil {
		return fmt.Errorf("path %q: %w", path, err)
	}
	return apiutil.ValidateK8SName(base)
}

// ValidateUpdate validates an update from an unidentified user (no controller exemption).
func (v *PackageRevisionValidator) ValidateUpdate(ctx context.Context, oldObj, newObj *v1alpha2.PackageRevision) (admission.Warnings, error) {
	return v.validateUpdateAs(ctx, oldObj, newObj, "")
}

// validateUpdateAs validates updates to a PackageRevision made by username.
func (v *PackageRevisionValidator) validateUpdateAs(ctx context.Context, oldObj, newObj *v1alpha2.PackageRevision, username string) (admission.Warnings, error) {
	// Validate immutable fields
	if err := v.validateImmutableFields(oldObj, newObj); err != nil {
		return nil, fmt.Errorf("immutable field validation failed: %w", err)
	}

	// spec.packageMetadata is only persisted (to the Kptfile) while a package is a Draft.
	if err := v.validatePackageMetadataMutable(oldObj, newObj, username); err != nil {
		return nil, fmt.Errorf("package metadata validation failed: %w", err)
	}

	// Subpackage clone/upgrade operations are only valid on Draft packages.
	if subpackageOperationChanged(oldObj.Spec.SubpackageOperation, newObj.Spec.SubpackageOperation) &&
		newObj.Spec.Lifecycle != v1alpha2.PackageRevisionLifecycleDraft {
		return nil, fmt.Errorf("subpackage operations are only allowed on Draft packages")
	}

	// Only validate lifecycle transition if lifecycle changed
	if oldObj.Spec.Lifecycle != newObj.Spec.Lifecycle {
		// Validate lifecycle transition
		if err := v.validateLifecycleTransition(oldObj.Spec.Lifecycle, newObj.Spec.Lifecycle); err != nil {
			return nil, fmt.Errorf("lifecycle transition validation failed: %w", err)
		}

		// Validate render race prevention for non-Draft transitions
		if newObj.Spec.Lifecycle != v1alpha2.PackageRevisionLifecycleDraft {
			if err := v.validateRenderRacePrevention(oldObj.Spec.Lifecycle, newObj); err != nil {
				return nil, fmt.Errorf("render race prevention failed: %w", err)
			}
			if oldObj.Spec.Lifecycle == v1alpha2.PackageRevisionLifecycleDraft {
				if err := validatePackageMetadataSynced(oldObj); err != nil {
					return nil, fmt.Errorf("render race prevention failed: %w", err)
				}
			}
		}

		// Block DeletionProposed while dependents exist, before the destructive step.
		// Otherwise a blocked version is left in DeletionProposed and must be reverted.
		if newObj.Spec.Lifecycle == v1alpha2.PackageRevisionLifecycleDeletionProposed {
			if err := v.validateUpstreamReferences(ctx, newObj); err != nil {
				return nil, fmt.Errorf("cannot propose deletion: %w", err)
			}
		}
	}

	return nil, nil
}

// ValidateDelete validates deletion of a PackageRevision.
// Check ordering:
//  1. DeletionTimestamp (K8s GC already accepted a prior DELETE) - allow
//  2. Upstream references (data integrity) - block if dependents exist
//  3. Published lifecycle - block unless owner repo is gone (cascade deletion)
func (v *PackageRevisionValidator) ValidateDelete(ctx context.Context, obj *v1alpha2.PackageRevision) (admission.Warnings, error) {
	// Allow if marked for GC (K8s cascade deletion already accepted).
	if obj.DeletionTimestamp != nil {
		return nil, nil
	}

	// Block if other packages depend on this one (data integrity).
	if err := v.validateUpstreamReferences(ctx, obj); err != nil {
		return nil, fmt.Errorf("upstream reference validation failed: %w", err)
	}

	// Enforce lifecycle constraint: Published packages must transition to DeletionProposed first.
	// Exception: cascade deletion (owning Repository is gone or being deleted).
	if obj.Spec.Lifecycle == v1alpha2.PackageRevisionLifecyclePublished {
		if !v.isOwnerRepoGone(ctx, obj) {
			return nil, fmt.Errorf("cannot delete Published package directly; transition to DeletionProposed first")
		}
	}

	return nil, nil
}

// isOwnerRepoGone returns true if the owning Repository is not found or is being deleted.
// This detects cascade deletion scenarios where K8s GC is cleaning up orphaned PackageRevisions.
func (v *PackageRevisionValidator) isOwnerRepoGone(ctx context.Context, pr *v1alpha2.PackageRevision) bool {
	repo := &configapi.Repository{}
	err := v.client.Get(ctx, types.NamespacedName{
		Namespace: pr.Namespace,
		Name:      pr.Spec.RepositoryName,
	}, repo)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return true
		}
		// On transient errors, assume repo exists (fail closed — block the delete).
		log.FromContext(ctx).V(3).Info("failed to check owner repository", "error", err)
		return false
	}
	// Repo exists but is being deleted — cascade deletion in progress.
	return repo.DeletionTimestamp != nil
}

// validateRepositoryAnnotation checks that the repository exists and has v1alpha2-migration annotation.
func (v *PackageRevisionValidator) validateRepositoryAnnotation(ctx context.Context, pr *v1alpha2.PackageRevision) error {
	if v.client == nil {
		return fmt.Errorf("internal error: validator client is nil")
	}

	repo := &configapi.Repository{}
	repoKey := types.NamespacedName{
		Namespace: pr.Namespace,
		Name:      pr.Spec.RepositoryName,
	}

	if err := v.client.Get(ctx, repoKey, repo); err != nil {
		return fmt.Errorf("repository %s/%s not found: %w", pr.Namespace, pr.Spec.RepositoryName, err)
	}

	annotationValue, hasAnnotation := repo.Annotations[configapi.AnnotationKeyV1Alpha2Migration]
	if !hasAnnotation || annotationValue != configapi.AnnotationValueMigrationEnabled {
		return fmt.Errorf("repository %s/%s not enabled for v1alpha2", repo.Namespace, repo.Name)
	}

	return nil
}

// validateWorkspaceUniqueness ensures no other PackageRevision exists with same repo+package+workspace.
// Filters by spec.repositoryName (present at creation) rather than the repository label
// (applied async by the PR controller) to avoid a race on concurrent CREATEs.
func (v *PackageRevisionValidator) validateWorkspaceUniqueness(ctx context.Context, pr *v1alpha2.PackageRevision) error {
	// Indexed by repository/package/workspace in the cache, so only the matching
	// candidates are copied instead of every PackageRevision in the namespace.
	// The exact comparison below stays, so the index key only has to narrow the set.
	prList := &v1alpha2.PackageRevisionList{}
	if err := v.client.List(ctx, prList,
		client.InNamespace(pr.Namespace),
		client.MatchingFields{WorkspaceKeyIndex: WorkspaceKey(pr.Spec.RepositoryName, pr.Spec.PackageName, pr.Spec.WorkspaceName)},
	); err != nil {
		return fmt.Errorf("failed to list PackageRevisions for workspace uniqueness check: %w", err)
	}

	for _, p := range prList.Items {
		if p.Name == pr.Name && p.Name != "" {
			continue
		}
		if p.Spec.RepositoryName == pr.Spec.RepositoryName &&
			p.Spec.PackageName == pr.Spec.PackageName &&
			p.Spec.WorkspaceName == pr.Spec.WorkspaceName {
			return fmt.Errorf("workspace %s already exists for package %s", pr.Spec.WorkspaceName, pr.Spec.PackageName)
		}
	}

	return nil
}

// validateImmutableFields checks that repository, packageName, workspaceName, and source are not modified.
func (v *PackageRevisionValidator) validateImmutableFields(oldPR, newPR *v1alpha2.PackageRevision) error {
	if oldPR.Spec.RepositoryName != newPR.Spec.RepositoryName {
		return fmt.Errorf("repository field is immutable")
	}
	if oldPR.Spec.PackageName != newPR.Spec.PackageName {
		return fmt.Errorf("packageName field is immutable")
	}
	if oldPR.Spec.WorkspaceName != newPR.Spec.WorkspaceName {
		return fmt.Errorf("workspaceName field is immutable")
	}
	if !sourceEqual(oldPR.Spec.Source, newPR.Spec.Source) {
		return fmt.Errorf("source field is immutable")
	}
	return nil
}

// validatePackageMetadataMutable rejects a spec.packageMetadata change unless the new lifecycle
// is Draft or the controllers made it. Only Drafts sync to the Kptfile, so any other edit
// would live on the CR alone and be lost when it is rebuilt from the DB and Git.
func (v *PackageRevisionValidator) validatePackageMetadataMutable(oldObj, newObj *v1alpha2.PackageRevision, username string) error {
	if newObj.Spec.Lifecycle == v1alpha2.PackageRevisionLifecycleDraft {
		return nil
	}
	if !packageMetadataChanged(oldObj.Spec.PackageMetadata, newObj.Spec.PackageMetadata) {
		return nil
	}
	if v.controllerUsername != "" && username == v.controllerUsername {
		return nil
	}
	return fmt.Errorf("spec.packageMetadata can only be changed while the package is a Draft, lifecycle is %s", newObj.Spec.Lifecycle)
}

// validatePackageMetadataSynced rejects leaving Draft while a spec.packageMetadata edit is not yet
// in the Kptfile. Sync and render are Draft-only, so the edit would leave the package stuck Pending.
// It checks the stored object: the metadata cannot change in the same request, and a typed client
// drops an empty map (omitempty), which would otherwise never match the recorded hash.
func validatePackageMetadataSynced(oldObj *v1alpha2.PackageRevision) error {
	if oldObj.Spec.PackageMetadata == nil {
		return nil
	}
	if v1alpha2.PackageMetadataHash(oldObj.Spec.PackageMetadata) != oldObj.Status.SyncedPackageMetadataHash {
		return fmt.Errorf("cannot change lifecycle until the spec.packageMetadata change is written to the Kptfile")
	}
	return nil
}

// packageMetadataChanged reports whether two values differ, treating nil and empty as equal.
func packageMetadataChanged(oldMeta, newMeta *v1alpha2.PackageMetadata) bool {
	if oldMeta == nil {
		oldMeta = &v1alpha2.PackageMetadata{}
	}
	if newMeta == nil {
		newMeta = &v1alpha2.PackageMetadata{}
	}
	return !v1alpha2.PackageMetadataEqual(oldMeta, newMeta)
}

// sourceEqual compares two Source specifications for equality.
func sourceEqual(s1, s2 *v1alpha2.PackageSource) bool {
	if (s1 == nil) != (s2 == nil) {
		return false
	}
	if s1 == nil {
		return true
	}

	if (s1.Init != nil) != (s2.Init != nil) {
		return false
	}
	if s1.Init != nil && !initEqual(s1.Init, s2.Init) {
		return false
	}

	if (s1.CloneFrom != nil) != (s2.CloneFrom != nil) {
		return false
	}
	if s1.CloneFrom != nil && !cloneFromEqual(s1.CloneFrom, s2.CloneFrom) {
		return false
	}

	if (s1.CopyFrom != nil) != (s2.CopyFrom != nil) {
		return false
	}
	if s1.CopyFrom != nil && s1.CopyFrom.Name != s2.CopyFrom.Name {
		return false
	}

	if (s1.Upgrade != nil) != (s2.Upgrade != nil) {
		return false
	}
	if s1.Upgrade != nil && !upgradeEqual(s1.Upgrade, s2.Upgrade) {
		return false
	}

	return true
}

// initEqual compares two Init specs for equality.
func initEqual(i1, i2 *v1alpha2.PackageInitSpec) bool {
	if i1 == nil || i2 == nil {
		return i1 == i2
	}
	if i1.Description != i2.Description || i1.Site != i2.Site {
		return false
	}
	if len(i1.Keywords) != len(i2.Keywords) {
		return false
	}
	for idx, kw := range i1.Keywords {
		if kw != i2.Keywords[idx] {
			return false
		}
	}
	return true
}

// cloneFromEqual compares two CloneFrom specs for equality.
func cloneFromEqual(c1, c2 *v1alpha2.UpstreamPackage) bool {
	if c1 == nil || c2 == nil {
		return c1 == c2
	}
	if c1.Type != c2.Type {
		return false
	}
	if (c1.Git != nil) != (c2.Git != nil) {
		return false
	}
	if c1.Git != nil {
		if c1.Git.Repo != c2.Git.Repo || c1.Git.Ref != c2.Git.Ref ||
			c1.Git.Directory != c2.Git.Directory || c1.Git.SecretRef.Name != c2.Git.SecretRef.Name {
			return false
		}
	}
	if (c1.UpstreamRef != nil) != (c2.UpstreamRef != nil) {
		return false
	}
	if c1.UpstreamRef != nil && c1.UpstreamRef.Name != c2.UpstreamRef.Name {
		return false
	}
	return true
}

// upgradeEqual compares two Upgrade specs for equality.
func upgradeEqual(u1, u2 *v1alpha2.PackageUpgradeSpec) bool {
	if u1 == nil || u2 == nil {
		return u1 == u2
	}
	return u1.OldUpstream.Name == u2.OldUpstream.Name &&
		u1.NewUpstream.Name == u2.NewUpstream.Name &&
		u1.CurrentPackage.Name == u2.CurrentPackage.Name &&
		u1.Strategy == u2.Strategy &&
		u1.ForceUpgrade == u2.ForceUpgrade
}

// subpackageOperationChanged returns true if the SubpackageOperation has been set or changed.
func subpackageOperationChanged(old, new *v1alpha2.SubpackageOperation) bool {
	if old == nil && new == nil {
		return false
	}
	if old == nil || new == nil {
		return true
	}
	if old.SubpackageDir != new.SubpackageDir {
		return true
	}
	if (old.CloneFrom == nil) != (new.CloneFrom == nil) {
		return true
	}
	if old.CloneFrom != nil && !cloneFromEqual(old.CloneFrom, new.CloneFrom) {
		return true
	}
	if (old.Upgrade == nil) != (new.Upgrade == nil) {
		return true
	}
	if old.Upgrade != nil && !upgradeEqual(old.Upgrade, new.Upgrade) {
		return true
	}
	return false
}

// validateLifecycleTransition checks if the lifecycle transition is allowed.
func (v *PackageRevisionValidator) validateLifecycleTransition(from, to v1alpha2.PackageRevisionLifecycle) error {
	return lifecycle.ValidateTransition(v.lifecyclePolicy, string(from), string(to))
}

// containsLifecycle checks if a lifecycle is in a list of lifecycles.
func containsLifecycle(lifecycles []v1alpha2.PackageRevisionLifecycle, target v1alpha2.PackageRevisionLifecycle) bool {
	return slices.Contains(lifecycles, target)
}

// validateRenderRacePrevention blocks lifecycle transitions while render is in progress,
// and blocks moving a Draft or Proposed package on when its last render failed.
func (v *PackageRevisionValidator) validateRenderRacePrevention(from v1alpha2.PackageRevisionLifecycle, pr *v1alpha2.PackageRevision) error {
	if pr.Status.RenderingPrrResourceVersion != "" {
		return fmt.Errorf("cannot change lifecycle while render is in progress")
	}

	observedVersion := pr.Status.ObservedPrrResourceVersion
	renderRequestAnnotation := ""
	if pr.Annotations != nil {
		renderRequestAnnotation = pr.Annotations[v1alpha2.AnnotationRenderRequest]
	}

	if renderRequestAnnotation != "" && observedVersion != renderRequestAnnotation {
		return fmt.Errorf("cannot change lifecycle until content is rendered")
	}

	// A package that is already published (DeletionProposed -> Published) is not gated.
	if from == v1alpha2.PackageRevisionLifecycleDraft || from == v1alpha2.PackageRevisionLifecycleProposed {
		for _, c := range pr.Status.Conditions {
			if c.Type == v1alpha2.ConditionRendered && c.Status == metav1.ConditionFalse {
				return fmt.Errorf("cannot change lifecycle because the last render failed: %s", c.Message)
			}
		}
		if reason, pending := OperationRenderPending(pr); pending {
			return fmt.Errorf("cannot change lifecycle until %s", reason)
		}
	}

	return nil
}

// OperationRenderPending reports whether content from spec.source or spec.subpackageOperation is
// not yet written or rendered, and what it waits for.
func OperationRenderPending(pr *v1alpha2.PackageRevision) (string, bool) {
	switch {
	case pr.Spec.Source != nil && pr.Status.CreationSource == "":
		return "spec.source is applied and rendered", true
	case pr.Spec.SubpackageOperation != nil &&
		SubpackageOperationHash(pr.Spec.SubpackageOperation) != pr.Status.LastSubpackageOperationHash:
		return "spec.subpackageOperation is applied and rendered", true
	case (pr.Status.CreationSource != "" || pr.Status.LastSubpackageOperationHash != "") &&
		!apimeta.IsStatusConditionTrue(pr.Status.Conditions, v1alpha2.ConditionRendered):
		return "the source or subpackage operation's content is rendered", true
	}
	return "", false
}

// SubpackageOperationHash returns the status.lastSubpackageOperationHash recorded once op has run.
func SubpackageOperationHash(op *v1alpha2.SubpackageOperation) string {
	b, err := yaml.Marshal(op)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// validateUpstreamReferences checks if any other PackageRevisions reference this one as upstream.
// Fails closed: if the list cannot be completed the delete is rejected (retry later).
func (v *PackageRevisionValidator) validateUpstreamReferences(ctx context.Context, pr *v1alpha2.PackageRevision) error {
	// Matches the validating webhook's default timeoutSeconds (30s) in the manifest.
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	// Indexed by upstream name in the cache, so only the matching dependents are copied.
	dependents := &v1alpha2.PackageRevisionList{}
	if err := v.client.List(ctx, dependents,
		client.InNamespace(pr.Namespace),
		client.MatchingFields{UpstreamNameIndex: pr.Name},
	); err != nil {
		log.FromContext(ctx).Error(err, "upstream reference check failed (blocking deletion)",
			"namespace", pr.Namespace)
		return fmt.Errorf("cannot verify upstream references (retry later): %w", err)
	}

	var blockers []string
	for i := range dependents.Items {
		p := &dependents.Items[i]
		if p.UID == pr.UID {
			continue
		}
		blockers = append(blockers, p.Namespace+"/"+p.Name)
	}

	if len(blockers) > 0 {
		return fmt.Errorf("PackageRevision referenced by %d downstream package(s): %s",
			len(blockers), formatBlockers(blockers))
	}
	return nil
}

// maxBlockersListed caps how many dependent names a blocked delete lists.
const maxBlockersListed = 20

// formatBlockers renders the blocker list, capped, with an overflow count.
func formatBlockers(blockers []string) string {
	if len(blockers) <= maxBlockersListed {
		return strings.Join(blockers, ", ")
	}
	return fmt.Sprintf("%s, ... (%d more)",
		strings.Join(blockers[:maxBlockersListed], ", "), len(blockers)-maxBlockersListed)
}

// Handle implements the admission.Handler interface for webhook registration.
// It dispatches to the validator's methods based on the operation type.
func (v *PackageRevisionValidator) Handle(ctx context.Context, req admission.Request) admission.Response {
	switch req.Operation {
	case admissionv1.Create:
		return v.handleCreate(ctx, req)
	case admissionv1.Update:
		return v.handleUpdate(ctx, req)
	case admissionv1.Delete:
		return v.handleDelete(ctx, req)
	default:
		return admission.Allowed("")
	}
}

// handleCreate processes CREATE admission requests.
func (v *PackageRevisionValidator) handleCreate(ctx context.Context, req admission.Request) admission.Response {
	pr, errResp := v.unmarshalPackageRevision(req.Object.Raw, "object")
	if errResp != nil {
		return *errResp
	}
	_, err := v.ValidateCreate(ctx, pr)
	if err != nil {
		return admission.Denied(err.Error())
	}
	return admission.Allowed("")
}

// handleUpdate processes UPDATE admission requests.
func (v *PackageRevisionValidator) handleUpdate(ctx context.Context, req admission.Request) admission.Response {
	oldPR := &v1alpha2.PackageRevision{}
	// OldObject is optional, only unmarshal if present
	if len(req.OldObject.Raw) > 0 {
		errResp := v.unmarshalInto(req.OldObject.Raw, oldPR, "old object")
		if errResp != nil {
			return *errResp
		}
	}

	newPR, errResp := v.unmarshalPackageRevision(req.Object.Raw, "object")
	if errResp != nil {
		return *errResp
	}

	_, err := v.validateUpdateAs(ctx, oldPR, newPR, req.UserInfo.Username)
	if err != nil {
		return admission.Denied(err.Error())
	}
	return admission.Allowed("")
}

// handleDelete processes DELETE admission requests.
func (v *PackageRevisionValidator) handleDelete(ctx context.Context, req admission.Request) admission.Response {
	pr, errResp := v.unmarshalPackageRevision(req.OldObject.Raw, "delete object")
	if errResp != nil {
		return *errResp
	}

	_, err := v.ValidateDelete(ctx, pr)
	if err != nil {
		return admission.Denied(err.Error())
	}
	return admission.Allowed("")
}

// unmarshalPackageRevision unmarshals raw bytes into a PackageRevision, handling empty and malformed data.
func (v *PackageRevisionValidator) unmarshalPackageRevision(raw []byte, fieldName string) (*v1alpha2.PackageRevision, *admission.Response) {
	pr := &v1alpha2.PackageRevision{}
	errResp := v.unmarshalInto(raw, pr, fieldName)
	if errResp != nil {
		return nil, errResp
	}
	return pr, nil
}

// unmarshalInto unmarshals raw bytes into a target object, handling empty and malformed data.
func (v *PackageRevisionValidator) unmarshalInto(raw []byte, target any, fieldName string) *admission.Response {
	if len(raw) == 0 {
		resp := admission.Errored(http.StatusBadRequest, fmt.Errorf("%s is empty", fieldName))
		return &resp
	}
	if err := json.Unmarshal(raw, target); err != nil {
		resp := admission.Errored(http.StatusBadRequest, fmt.Errorf("failed to unmarshal %s: %w", fieldName, err))
		return &resp
	}
	return nil
}

// UpstreamNameIndex is the controller cache index over the names of the
// PackageRevisions each package references as an upstream. The controller
// registers it, and the deletion guard queries it. It is not a spec or status field.
const UpstreamNameIndex = "index.upstreamNames"

// WorkspaceKeyIndex is the controller cache index over the repository, package
// and workspace of each PackageRevision. The controller registers it, and the
// workspace uniqueness check queries it. It is not a spec or status field.
const WorkspaceKeyIndex = "index.workspaceKey"

// WorkspaceKey builds the WorkspaceKeyIndex value for a repository, package and workspace.
func WorkspaceKey(repositoryName, packageName, workspaceName string) string {
	return repositoryName + "/" + packageName + "/" + workspaceName
}
