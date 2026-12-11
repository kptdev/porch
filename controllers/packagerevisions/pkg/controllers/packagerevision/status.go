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
	"maps"
	"slices"
	"strings"
	"time"

	kptfilev1 "github.com/kptdev/kpt/api/kptfile/v1"
	porchv1alpha2 "github.com/kptdev/porch/api/porch/v1alpha2"
	configtypes "github.com/kptdev/porch/config/types"
	"github.com/kptdev/porch/pkg/repository"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	fieldManagerPRController             = "packagerev-controller"
	fieldManagerPRControllerRender       = "packagerev-controller-render"
	fieldManagerPRControllerKptfile      = "packagerev-controller-kptfile"
	fieldManagerPRControllerLabels       = "packagerev-controller-labels"
	fieldManagerPRControllerMetadataSync = "packagerev-controller-metadata-sync"

	// Prefix for mirrored Kptfile labels in object metadata.labels.
	// Enables field selectors via label queries: -l porch.kpt.dev/kptfile-label__key=value
	// Slash is escaped as double-underscore per Kubernetes label key restrictions.
	kptfileLabelPrefix = "porch.kpt.dev/kptfile-label__"
)

const (
	// statusReadbackInterval is how long to wait between readback attempts while
	// the informer cache catches up with the status write.
	statusReadbackInterval = 100 * time.Millisecond
	// statusReadbackDeadline bounds the total readback wait; a persistent miss
	// returns an error so the caller requeues instead of blocking the worker.
	statusReadbackDeadline = 2 * time.Second

	// transientRetryReasonInternal is the Ready-condition reason set only while
	// requeuing on a transient error. pendingSince keys the retry deadline off it
	// so the streak isn't contaminated by other Pending states (render guard,
	// "awaiting render"). Internal controller value, not public API vocabulary.
	transientRetryReasonInternal = "TransientRetry"
)

// updateStatusWithRetry persists completion markers (CreationSource,
// LastSubpackageOperationHash) and confirms they landed by reading back. Critical
// for idempotency: callers must not replay the already-committed git mutation, so
// a failure returns an error for the caller to requeue rather than proceeding with
// unconfirmed status. It polls the cached read every statusReadbackInterval for up
// to statusReadbackDeadline to let the informer cache catch up.
func (r *PackageRevisionReconciler) updateStatusWithRetry(
	ctx context.Context,
	pr *porchv1alpha2.PackageRevision,
	content repository.PackageContent,
	creationSource string,
	lastSubpackageOperationHash string,
	conditions ...metav1.Condition) error {

	r.updateStatus(ctx, pr, content, creationSource, lastSubpackageOperationHash, conditions...)

	deadline := time.Now().Add(statusReadbackDeadline)
	var lastErr error
	for {
		fresh := &porchv1alpha2.PackageRevision{}
		if err := r.Get(ctx, client.ObjectKeyFromObject(pr), fresh); err != nil {
			lastErr = fmt.Errorf("failed to read status after patch: %w", err)
		} else if (creationSource == "" || fresh.Status.CreationSource == creationSource) &&
			(lastSubpackageOperationHash == "" || fresh.Status.LastSubpackageOperationHash == lastSubpackageOperationHash) {
			return nil
		} else {
			lastErr = fmt.Errorf("completion status not yet visible after patch")
		}
		if time.Now().After(deadline) {
			return lastErr
		}
		select {
		case <-time.After(statusReadbackInterval):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// updateStatus applies the PR-controller-owned status fields via SSA, logging any failure.
// When content is non-nil and represents a published package, publish metadata
// (revision, publishedBy, publishedAt) is included in the apply.
func (r *PackageRevisionReconciler) updateStatus(
	ctx context.Context,
	pr *porchv1alpha2.PackageRevision,
	content repository.PackageContent,
	creationSource string,
	lastSubpackageOperationHash string,
	conditions ...metav1.Condition) {

	if err := r.tryUpdateStatus(ctx, pr, content, creationSource, lastSubpackageOperationHash, conditions...); err != nil {
		log.FromContext(ctx).Error(err, "failed to apply status")
	}
}

// tryUpdateStatus is updateStatus returning the apply error, for callers that must retry a failed write.
func (r *PackageRevisionReconciler) tryUpdateStatus(
	ctx context.Context,
	pr *porchv1alpha2.PackageRevision,
	content repository.PackageContent,
	creationSource string,
	lastSubpackageOperationHash string,
	conditions ...metav1.Condition) error {

	if creationSource == "" {
		creationSource = pr.Status.CreationSource
	}

	if lastSubpackageOperationHash == "" {
		lastSubpackageOperationHash = pr.Status.LastSubpackageOperationHash
	}

	status := porchv1alpha2.PackageRevisionStatus{
		ObservedGeneration:          pr.Generation,
		Conditions:                  keepTransitionTimes(pr.Status.Conditions, conditions),
		CreationSource:              creationSource,
		LastSubpackageOperationHash: lastSubpackageOperationHash,
	}

	// Preserve existing publish metadata: this SSA apply uses one field manager, so
	// omitting these on a condition-only call (content=nil) would reset them to zero
	// and regress an already-published revision to Revision=0.
	status.Revision = pr.Status.Revision
	status.PublishedBy = pr.Status.PublishedBy
	status.PublishedAt = pr.Status.PublishedAt
	status.SelfLock = pr.Status.SelfLock
	status.UpstreamLock = pr.Status.UpstreamLock
	status.ResourcesSizeBytes = pr.Status.ResourcesSizeBytes

	if content != nil {
		if porchv1alpha2.LifecycleIsPublished(porchv1alpha2.PackageRevisionLifecycle(content.Lifecycle(ctx))) {
			status.Revision = content.Key().Revision
			commitTime, commitAuthor := content.GetCommitInfo()
			status.PublishedBy = commitAuthor
			if !commitTime.IsZero() {
				t := metav1.NewTime(commitTime)
				status.PublishedAt = &t
			}
		}
		if _, selfLock, err := content.GetLock(ctx); err == nil {
			status.SelfLock = porchv1alpha2.KptLocatorToLocator(selfLock)
		}
		if _, upstreamLock, err := content.GetUpstreamLock(ctx); err == nil {
			status.UpstreamLock = porchv1alpha2.KptLocatorToLocator(upstreamLock)
		}
		// Content reads come from PRRStore via the facade, so the size reflects
		// the latest pushed/rendered resources.
		if resources, err := content.GetResourceContents(ctx); err == nil {
			status.ResourcesSizeBytes = repository.CalculateResourcesSize(resources)
		}
	}

	applyObj := &porchv1alpha2.PackageRevision{
		TypeMeta: metav1.TypeMeta{
			Kind:       "PackageRevision",
			APIVersion: porchv1alpha2.SchemeGroupVersion.Identifier(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      pr.Name,
			Namespace: pr.Namespace,
		},
		Status: status,
	}

	// Ready is not merged back into pr: transient-retry paths read the streak start from the
	// reconcile's starting Ready condition (pendingSince) after writing an intermediate Ready.
	return r.Status().Patch(ctx, applyObj, client.Apply, client.FieldOwner(fieldManagerPRController), client.ForceOwnership)
}

// updateRenderStatus patches render tracking fields and Rendered condition via SSA.
// Uses a separate field manager to avoid stomping fields owned by updateStatus.
// Returns the patch error so callers that depend on the Rendered condition being
// durably persisted (e.g. the post-draft "awaiting render" marker) can requeue and
// retry instead of silently leaving the PackageRevision stuck.
func (r *PackageRevisionReconciler) updateRenderStatus(ctx context.Context, pr *porchv1alpha2.PackageRevision, renderingVersion, observedVersion string, conditions ...metav1.Condition) error {
	status := porchv1alpha2.PackageRevisionStatus{
		RenderingPrrResourceVersion: renderingVersion,
		ObservedPrrResourceVersion:  observedVersion,
		Conditions:                  keepTransitionTimes(pr.Status.Conditions, conditions),
	}

	if observedVersion == "" {
		status.ObservedPrrResourceVersion = pr.Status.ObservedPrrResourceVersion
	}

	applyObj := &porchv1alpha2.PackageRevision{
		TypeMeta: metav1.TypeMeta{
			Kind:       "PackageRevision",
			APIVersion: porchv1alpha2.SchemeGroupVersion.Identifier(),
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      pr.Name,
			Namespace: pr.Namespace,
		},
		Status: status,
	}

	// Cloned before the patch: decoding the response into applyObj may reuse the slice.
	applied := slices.Clone(status.Conditions)
	if err := r.Status().Patch(ctx, applyObj, client.Apply, client.FieldOwner(fieldManagerPRControllerRender), client.ForceOwnership); err != nil {
		log.FromContext(ctx).Error(err, "failed to update render status")
		return err
	}
	mergeConditions(pr, applied)
	return nil
}

// refreshRenderedGeneration bumps the Rendered condition's observedGeneration
// when no render is needed but the condition is stale (e.g. after lifecycle patch).
// It preserves all other condition fields (reason, message, lastTransitionTime)
// to avoid misleading status churn. Returns the apply error; most callers treat it as best-effort.
func (r *PackageRevisionReconciler) refreshRenderedGeneration(ctx context.Context, pr *porchv1alpha2.PackageRevision) error {
	for _, c := range pr.Status.Conditions {
		if c.Type == porchv1alpha2.ConditionRendered && c.Status == metav1.ConditionTrue && c.ObservedGeneration < pr.Generation {
			// Only bump observedGeneration — preserve existing reason, message, and transition time.
			c.ObservedGeneration = pr.Generation
			return r.updateRenderStatus(ctx, pr, pr.Status.RenderingPrrResourceVersion, "", c)
		}
	}
	return nil
}

// setFailedConditionsAndLog logs the error and sets Ready=False and Rendered=False.
// Rendered is set even though rendering was never attempted — the package
// content didn't land successfully, so "not rendered" is accurate.
func (r *PackageRevisionReconciler) setFailedConditionsAndLog(ctx context.Context, pr *porchv1alpha2.PackageRevision, operationType string, err error) error {
	log.FromContext(ctx).Error(err, "source execution failed", "operationType", operationType)
	// Rendered is written through the render field manager, which owns it. If the
	// main manager wrote it here, a later apply carrying only Ready would remove the
	// fields it owned and leave an invalid Rendered condition.
	_ = r.updateRenderStatus(ctx, pr, pr.Status.RenderingPrrResourceVersion, "",
		renderedCondition(pr.Generation, metav1.ConditionFalse, porchv1alpha2.ReasonFailed, err.Error()),
	)
	r.updateStatus(ctx, pr, nil, "", "",
		readyCondition(pr.Generation, metav1.ConditionFalse, porchv1alpha2.ReasonFailed, err.Error()),
	)
	return err
}

func (r *PackageRevisionReconciler) setRenderFailed(ctx context.Context, pr *porchv1alpha2.PackageRevision, err error) {
	// Pass the render-request annotation as observedVersion so the controller
	// records that this request was processed (even though it failed).
	// Without this, the render trigger keeps re-firing indefinitely.
	observed := pr.Annotations[porchv1alpha2.AnnotationRenderRequest]
	// Best-effort: executeRender already returns the render error to the caller,
	// which requeues with backoff, so a failure to persist the Rendered=False marker
	// here is retried on the next reconcile.
	_ = r.updateRenderStatus(ctx, pr, "", observed,
		renderedCondition(pr.Generation, metav1.ConditionFalse, porchv1alpha2.ReasonRenderFailed, err.Error()),
	)
	// Also set Ready=False — a failed render means the package is not ready.
	r.updateStatus(ctx, pr, nil, "", "",
		readyCondition(pr.Generation, metav1.ConditionFalse, porchv1alpha2.ReasonRenderFailed, "render failed"),
	)
}

// keepTransitionTimes keeps the existing LastTransitionTime for conditions whose status and reason are unchanged.
// A fresh timestamp on an unchanged condition makes every status apply an etcd write.
func keepTransitionTimes(existing, conditions []metav1.Condition) []metav1.Condition {
	if len(conditions) == 0 || len(existing) == 0 {
		return conditions
	}
	out := make([]metav1.Condition, len(conditions))
	for i, c := range conditions {
		out[i] = c
		for _, e := range existing {
			if e.Type == c.Type && e.Status == c.Status && e.Reason == c.Reason {
				out[i].LastTransitionTime = e.LastTransitionTime
				break
			}
		}
	}
	return out
}

// mergeConditions records successfully applied render conditions on pr by type, keeping other conditions,
// so a terminal Rendered write after the "rendering" marker compares against the marker, not the pre-render state.
func mergeConditions(pr *porchv1alpha2.PackageRevision, applied []metav1.Condition) {
	for _, c := range applied {
		i := slices.IndexFunc(pr.Status.Conditions, func(e metav1.Condition) bool { return e.Type == c.Type })
		if i >= 0 {
			pr.Status.Conditions[i] = c
		} else {
			pr.Status.Conditions = append(pr.Status.Conditions, c)
		}
	}
}

func readyCondition(generation int64, status metav1.ConditionStatus, reason, message string) metav1.Condition {
	return metav1.Condition{
		Type:               porchv1alpha2.ConditionReady,
		Status:             status,
		Reason:             reason,
		Message:            message,
		LastTransitionTime: metav1.Now(),
		ObservedGeneration: generation,
	}
}

// transientRetryCondition returns the Ready=False transient-retry condition for message.
// It keeps the LastTransitionTime of the streak's first retry, so pendingExpired measures
// the elapsed time since the streak began rather than since the latest retry.
func transientRetryCondition(pr *porchv1alpha2.PackageRevision, message string) metav1.Condition {
	cond := readyCondition(pr.Generation, metav1.ConditionFalse, transientRetryReasonInternal, message)
	if since := pendingSince(pr); !since.IsZero() {
		cond.LastTransitionTime = metav1.NewTime(since)
	}
	return cond
}

func renderedCondition(generation int64, status metav1.ConditionStatus, reason, message string) metav1.Condition {
	return metav1.Condition{
		Type:               porchv1alpha2.ConditionRendered,
		Status:             status,
		Reason:             reason,
		Message:            message,
		LastTransitionTime: metav1.Now(),
		ObservedGeneration: generation,
	}
}

// pendingSince returns the time the Ready condition first entered the
// transient-retry state, based on its LastTransitionTime. It returns the zero
// time unless the current Ready condition is False with reason
// transientRetryReasonInternal — i.e. the streak is scoped specifically to
// transient-error retries. Any other Ready state (success, terminal Failed, or a
// different Pending reason such as the render-guard block) yields the zero time,
// so an unrelated Pending state can't contaminate the transient-retry deadline.
func pendingSince(pr *porchv1alpha2.PackageRevision) time.Time {
	for i := range pr.Status.Conditions {
		c := &pr.Status.Conditions[i]
		if c.Type == porchv1alpha2.ConditionReady {
			if c.Status == metav1.ConditionFalse && c.Reason == transientRetryReasonInternal {
				return c.LastTransitionTime.Time
			}
			return time.Time{}
		}
	}
	return time.Time{}
}

// pendingExpired reports whether the Ready condition has been continuously in
// the transient-retry state (reason transientRetryReasonInternal) for at least
// the given deadline. Used to escalate a transient retry streak to a terminal
// failure instead of requeuing forever.
func pendingExpired(pr *porchv1alpha2.PackageRevision, deadline configtypes.Duration) bool {
	since := pendingSince(pr)
	if since.IsZero() {
		return false
	}
	return time.Since(since) >= deadline.Duration
}

// updateKptfileFields updates the CRD with Kptfile-derived fields after render.
// Uses the main PR controller field manager with ForceOwnership to take
// ownership from the repo controller (which sets these on create).
func (r *PackageRevisionReconciler) updateKptfileFields(ctx context.Context, pr *porchv1alpha2.PackageRevision, kf kptfilev1.KptFile) {
	log := log.FromContext(ctx)

	gates := porchv1alpha2.KptfileToReadinessGates(kf)
	meta := porchv1alpha2.KptfileToPackageMetadata(kf)
	conds := porchv1alpha2.KptfileToPackageConditions(kf)

	if len(gates) == 0 && meta == nil && len(conds) == 0 {
		return
	}

	// Batch spec fields into single SSA patch to ensure atomic updates.
	// Multiple separate patches can cause visibility issues where subsequent reads don't see all changes.
	spec := porchv1alpha2.PackageRevisionSpec{}
	hasSpecFields := false

	if len(gates) > 0 {
		spec.ReadinessGates = gates
		hasSpecFields = true
	}

	// Kptfile is authoritative source for metadata. Sync if it differs from spec.
	if meta != nil && !porchv1alpha2.PackageMetadataEqual(pr.Spec.PackageMetadata, meta) {
		spec.PackageMetadata = meta
		hasSpecFields = true
	}

	var specErr error
	if hasSpecFields {
		specErr = r.applySpec(ctx, pr, spec)
	}
	// Record the copy so the CRD → Kptfile sync doesn't treat it as a user edit.
	if meta != nil && specErr == nil {
		r.recordSyncedPackageMetadata(ctx, pr, storedPackageMetadata(meta))
	}

	// Mirror Kptfile labels into object metadata.labels for field selector queries.
	// Uses a dedicated field manager to avoid SSA conflicts with spec fields above.
	// Optimization: Skips apply if labels already match current state (e.g., if seeded
	// by repo controller during migration). This avoids redundant field manager writes.
	var kfLabels map[string]string
	if meta != nil {
		kfLabels = meta.Labels
	}
	objLabels, labelsChanged := kptfileLabelsToObjectLabels(pr.Labels, kfLabels)
	if labelsChanged {
		r.applyObjectLabels(ctx, pr, objLabels)
	}

	// Apply conditions via status API (separate endpoint from spec).
	if len(conds) > 0 {
		log.V(3).Info("syncing package conditions from Kptfile", "conditionCount", len(conds))
		r.applyStatus(ctx, pr, porchv1alpha2.PackageRevisionStatus{PackageConditions: conds})
	}
}

func (r *PackageRevisionReconciler) applySpec(ctx context.Context, pr *porchv1alpha2.PackageRevision, spec porchv1alpha2.PackageRevisionSpec) error {
	obj := &porchv1alpha2.PackageRevision{
		TypeMeta:   metav1.TypeMeta{Kind: "PackageRevision", APIVersion: porchv1alpha2.SchemeGroupVersion.Identifier()},
		ObjectMeta: metav1.ObjectMeta{Name: pr.Name, Namespace: pr.Namespace},
		Spec:       spec,
	}
	if err := r.Patch(ctx, obj, client.Apply, client.FieldOwner(fieldManagerPRControllerKptfile), client.ForceOwnership); err != nil {
		log.FromContext(ctx).Error(err, "failed to apply spec fields")
		return err
	}
	return nil
}

func (r *PackageRevisionReconciler) applyStatus(ctx context.Context, pr *porchv1alpha2.PackageRevision, status porchv1alpha2.PackageRevisionStatus) {
	obj := &porchv1alpha2.PackageRevision{
		TypeMeta:   metav1.TypeMeta{Kind: "PackageRevision", APIVersion: porchv1alpha2.SchemeGroupVersion.Identifier()},
		ObjectMeta: metav1.ObjectMeta{Name: pr.Name, Namespace: pr.Namespace},
		Status:     status,
	}
	if err := r.Status().Patch(ctx, obj, client.Apply, client.FieldOwner(fieldManagerPRControllerKptfile), client.ForceOwnership); err != nil {
		log.FromContext(ctx).Error(err, "failed to apply status fields")
	}
}

func (r *PackageRevisionReconciler) applyObjectLabels(ctx context.Context, pr *porchv1alpha2.PackageRevision, labels map[string]string) {
	log := log.FromContext(ctx)

	obj := &porchv1alpha2.PackageRevision{
		TypeMeta:   metav1.TypeMeta{Kind: "PackageRevision", APIVersion: porchv1alpha2.SchemeGroupVersion.Identifier()},
		ObjectMeta: metav1.ObjectMeta{Name: pr.Name, Namespace: pr.Namespace, Labels: labels},
	}
	// Dedicated field manager avoids SSA conflicts with applySpec (which owns spec fields).
	if err := r.Patch(ctx, obj, client.Apply, client.FieldOwner(fieldManagerPRControllerLabels), client.ForceOwnership); err != nil {
		log.Error(err, "failed to apply object labels")
	}
}

// kptfileLabelsToObjectLabels mirrors Kptfile labels into object metadata.labels
// with a reserved prefix, enabling field selectors via label queries.
// Kptfile labels with "/" are escaped to "__" for Kubernetes label key compatibility.
// Only labels are mirrored (not annotations per spike findings).
// Kptfile label keys/values must be Kubernetes-valid (keys ≤253 chars, values ≤63 chars, alphanumerics/- /_/. only).
// Returns the updated labels and a bool indicating whether they changed.
func kptfileLabelsToObjectLabels(current, kptfileLabels map[string]string) (map[string]string, bool) {
	if len(kptfileLabels) == 0 {
		// No Kptfile labels; remove any existing mirror labels from current.
		updated := make(map[string]string)
		changed := false
		for k, v := range current {
			if !strings.HasPrefix(k, kptfileLabelPrefix) {
				updated[k] = v
			} else {
				changed = true
			}
		}
		// Return empty map (not nil) if no labels remain, so SSA clears the field.
		if len(updated) == 0 {
			updated = map[string]string{}
		}
		return updated, changed
	}

	// Build desired Kptfile mirror labels: sort for determinism, then apply.
	desired := make(map[string]string)
	keys := slices.Sorted(maps.Keys(kptfileLabels))
	for _, k := range keys {
		// Escape "/" as "__" to fit Kubernetes label key constraints.
		mirrorKey := kptfileLabelPrefix + strings.ReplaceAll(k, "/", "__")
		val := kptfileLabels[k]

		// Validate label key and value against Kubernetes constraints.
		if err := validateLabelKeyValue(mirrorKey, val); err != nil {
			// Invalid labels are silently skipped (not mirrored to object labels)
			continue
		}
		desired[mirrorKey] = val
	}

	// Merge with non-mirror labels from current.
	updated := make(map[string]string)
	for k, v := range current {
		if !strings.HasPrefix(k, kptfileLabelPrefix) {
			updated[k] = v
		}
	}
	maps.Copy(updated, desired)

	// Check if changed by comparing against current.
	changed := !maps.Equal(current, updated)
	return updated, changed
}

// validateLabelKeyValue checks if a label key/value pair conforms to Kubernetes constraints.
// Keys can be domain-prefixed (prefix/name) where prefix is a DNS domain and name follows label rules.
// Non-prefixed keys: max 253 chars, alphanumerics/- /_/. only.
// Values: max 63 chars, alphanumerics/- /_ only.
func validateLabelKeyValue(key, value string) error {
	if len(key) > 253 {
		return fmt.Errorf("label key exceeds 253 chars: %d", len(key))
	}
	if len(value) > 63 {
		return fmt.Errorf("label value exceeds 63 chars: %d", len(value))
	}

	// Check if key has domain prefix (contains "/" that separates domain from name)
	parts := strings.SplitN(key, "/", 2)
	if len(parts) == 2 {
		// Domain-prefixed key: validate domain and name separately
		if !isValidDNSDomain(parts[0]) {
			return fmt.Errorf("invalid domain prefix in label key: %s", parts[0])
		}
		if !isValidLabelKeyChars(parts[1]) {
			return fmt.Errorf("invalid label name part in key: %s", parts[1])
		}
	} else {
		// Non-prefixed key: alphanumerics, -, _, . only; must start/end with alphanumeric
		if !isValidLabelKeyChars(key) {
			return fmt.Errorf("label key contains invalid characters: %s", key)
		}
	}

	// Validate value: alphanumerics, -, _ allowed; must start/end with alphanumeric
	if !isValidLabelValueChars(value) {
		return fmt.Errorf("label value contains invalid characters: %s", value)
	}
	return nil
}

// isValidDNSDomain checks if a string is a valid DNS domain name.
func isValidDNSDomain(domain string) bool {
	if len(domain) == 0 || len(domain) > 253 {
		return false
	}
	// DNS labels separated by dots; each label alphanumeric/hyphen, start/end with alphanumeric
	labels := strings.Split(domain, ".")
	for _, label := range labels {
		if len(label) == 0 || len(label) > 63 {
			return false
		}
		if !isAlphanumeric(label[0]) || !isAlphanumeric(label[len(label)-1]) {
			return false
		}
		for _, ch := range label {
			if ch > 127 {
				return false
			}
			b := byte(ch)
			if !isAlphanumeric(b) && b != '-' {
				return false
			}
		}
	}
	return true
}

// isValidLabelKeyChars checks if key conforms to Kubernetes label key character rules.
func isValidLabelKeyChars(key string) bool {
	if len(key) == 0 {
		return false
	}
	// Must start and end with alphanumeric
	if !isAlphanumeric(key[0]) || !isAlphanumeric(key[len(key)-1]) {
		return false
	}
	for _, ch := range key {
		if ch > 127 {
			// Non-ASCII character
			return false
		}
		b := byte(ch)
		if !isAlphanumeric(b) && b != '-' && b != '_' && b != '.' {
			return false
		}
	}
	return true
}

// isValidLabelValueChars checks if value conforms to Kubernetes label value character rules.
func isValidLabelValueChars(value string) bool {
	if len(value) == 0 {
		return true // Empty value is allowed
	}
	// Must start and end with alphanumeric
	if !isAlphanumeric(value[0]) || !isAlphanumeric(value[len(value)-1]) {
		return false
	}
	for _, ch := range value {
		if ch > 127 {
			// Non-ASCII character
			return false
		}
		b := byte(ch)
		if !isAlphanumeric(b) && b != '-' && b != '_' {
			return false
		}
	}
	return true
}

// isAlphanumeric checks if a byte is alphanumeric (0-9, a-z, A-Z).
func isAlphanumeric(ch byte) bool {
	return (ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z')
}

// storedPackageMetadata returns pm as the API server stores it after a typed patch:
// omitempty drops empty maps, so they read back as nil.
func storedPackageMetadata(pm *porchv1alpha2.PackageMetadata) *porchv1alpha2.PackageMetadata {
	out := &porchv1alpha2.PackageMetadata{Labels: pm.Labels, Annotations: pm.Annotations}
	if len(out.Labels) == 0 {
		out.Labels = nil
	}
	if len(out.Annotations) == 0 {
		out.Annotations = nil
	}
	return out
}
