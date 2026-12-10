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
	"encoding/json"
	"maps"

	kptfilev1 "github.com/kptdev/kpt/api/kptfile/v1"
	"github.com/kptdev/porch/api/porch/key"

	porchv1alpha2 "github.com/kptdev/porch/api/porch/v1alpha2"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/kustomize/kyaml/yaml"
)

// reconcilePackageMetadata syncs a user edit of spec.packageMetadata to the Kptfile.
// Only applies to Draft packages; Proposed and Published are immutable (aligns with v1alpha1).
func (r *PackageRevisionReconciler) reconcilePackageMetadata(ctx context.Context, pr *porchv1alpha2.PackageRevision, repoKey key.RepositoryKey) (*ctrl.Result, error) {
	log := log.FromContext(ctx)

	if !packageMetadataSyncDue(ctx, pr) {
		return nil, nil
	}

	// The cache can lag our own hash write; confirm against the API server before writing.
	fresh := &porchv1alpha2.PackageRevision{}
	if err := r.apiReader.Get(ctx, client.ObjectKeyFromObject(pr), fresh); err != nil {
		// Retry rather than continue: a render now would overwrite the pending edit.
		log.Error(err, "failed to re-read PackageRevision for metadata sync, will retry")
		return &ctrl.Result{RequeueAfter: reconciledRetryInterval}, nil
	}
	if !packageMetadataSyncDue(ctx, fresh) {
		return nil, nil
	}
	*pr = *fresh

	// Read and parse current package content.
	resources, kf, err := r.readAndParseKptfile(ctx, repoKey, pr)
	if err != nil {
		return nil, nil
	}

	// Apply metadata changes and sync to draft. Returns false if Kptfile already matches spec.
	result, err := r.applyAndWriteMetadata(ctx, repoKey, pr, resources, kf)
	if err != nil {
		return nil, nil
	}
	r.recordSyncedPackageMetadata(ctx, pr, pr.Spec.PackageMetadata)

	if result {
		return r.triggerRenderIfNeeded(ctx, pr)
	}

	return nil, nil
}

// packageMetadataSyncDue reports whether pr holds a spec.packageMetadata edit that should be
// written to the Kptfile now.
func packageMetadataSyncDue(ctx context.Context, pr *porchv1alpha2.PackageRevision) bool {
	log := log.FromContext(ctx)
	switch {
	case pr.Spec.Lifecycle != porchv1alpha2.PackageRevisionLifecycleDraft:
		// Only Draft packages can have metadata synced.
		return false
	case pr.Spec.PackageMetadata == nil:
		// Nothing to sync if user hasn't set packageMetadata.
		return false
	case !packageMetadataEdited(pr):
		// No user edit; any difference from the Kptfile is newer content.
		return false
	case pr.Annotations[porchv1alpha2.AnnotationRenderRequest] != pr.Status.ObservedPrrResourceVersion:
		// A render is pending from a PRR push; respect "PRR push wins" semantics.
		log.V(3).Info("render pending from PRR push, skipping metadata sync")
		return false
	case pr.Status.CreationSource != "" && !isRenderedTrue(pr):
		// Source render hasn't completed yet; content is still being initialized.
		log.V(3).Info("source render pending, skipping metadata sync")
		return false
	}
	return true
}

// packageMetadataEdited reports whether spec.packageMetadata changed since it was last synced
// with the Kptfile.
func packageMetadataEdited(pr *porchv1alpha2.PackageRevision) bool {
	return packageMetadataHash(pr.Spec.PackageMetadata) != pr.Status.SyncedPackageMetadataHash
}

// packageMetadataHash returns a stable hash of pm, or "" for nil. A nil map (unmanaged) and an
// empty map (clear) hash differently, matching applyMetadataMap.
func packageMetadataHash(pm *porchv1alpha2.PackageMetadata) string {
	if pm == nil {
		return ""
	}
	// No omitempty, so nil marshals as null and empty as {}. Map keys are sorted.
	b, err := json.Marshal(struct {
		Labels      map[string]string `json:"labels"`
		Annotations map[string]string `json:"annotations"`
	}{pm.Labels, pm.Annotations})
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// recordSyncedPackageMetadata records pm as synced with the Kptfile. Best-effort and not
// atomic with the spec copy, so a failure leaves the next reconcile treating spec as an edit.
func (r *PackageRevisionReconciler) recordSyncedPackageMetadata(ctx context.Context, pr *porchv1alpha2.PackageRevision, pm *porchv1alpha2.PackageMetadata) {
	hash := packageMetadataHash(pm)
	if hash == "" || hash == pr.Status.SyncedPackageMetadataHash {
		return
	}
	obj := &porchv1alpha2.PackageRevision{
		TypeMeta:   metav1.TypeMeta{Kind: "PackageRevision", APIVersion: porchv1alpha2.SchemeGroupVersion.Identifier()},
		ObjectMeta: metav1.ObjectMeta{Name: pr.Name, Namespace: pr.Namespace},
		Status:     porchv1alpha2.PackageRevisionStatus{SyncedPackageMetadataHash: hash},
	}
	if err := r.Status().Patch(ctx, obj, client.Apply, client.FieldOwner(fieldManagerPRControllerMetadataSync), client.ForceOwnership); err != nil {
		log.FromContext(ctx).Error(err, "failed to record synced packageMetadata")
		return
	}
	pr.Status.SyncedPackageMetadataHash = hash
}

// readAndParseKptfile reads all package resources and parses the Kptfile.
func (r *PackageRevisionReconciler) readAndParseKptfile(ctx context.Context, repoKey key.RepositoryKey, pr *porchv1alpha2.PackageRevision) (map[string]string, kptfilev1.KptFile, error) {
	log := log.FromContext(ctx)

	// Read via the content facade (PRRStore-backed), so metadata sync sees the
	// latest pushed/rendered content.
	var err error
	defer measurePkgRevResourcesGet(ctx, pr)(&err)

	resources, err := r.readPackageResources(ctx, repoKey, pr.Spec.PackageName, pr.Spec.WorkspaceName)
	if err != nil {
		log.Error(err, "failed to read resources")
		return nil, kptfilev1.KptFile{}, err
	}

	kf, err := kptfileFromResources(resources)
	if err != nil {
		log.Error(err, "failed to parse Kptfile")
		return nil, kptfilev1.KptFile{}, err
	}

	return resources, kf, nil
}

// applyAndWriteMetadata applies metadata changes and writes to a draft.
func (r *PackageRevisionReconciler) applyAndWriteMetadata(ctx context.Context, repoKey key.RepositoryKey, pr *porchv1alpha2.PackageRevision, resources map[string]string, kf kptfilev1.KptFile) (bool, error) {
	log := log.FromContext(ctx)

	// Apply spec.packageMetadata to Kptfile (merge mode).
	if !applyPackageMetadataToKptfile(&kf, pr) {
		return false, nil // No changes, nothing to write
	}

	// Serialize Kptfile.
	updatedKfBytes, err := yaml.MarshalWithOptions(&kf, &yaml.EncoderOptions{SeqIndent: yaml.WideSequenceStyle})
	if err != nil {
		log.Error(err, "failed to serialize Kptfile")
		return false, err
	}

	defer measurePkgRevResourcesUpdate(ctx, pr)(&err)

	// Create draft and write updated resources.
	draft, err := r.ContentAccess.CreateDraftFromExisting(ctx, repoKey, pr.Spec.PackageName, pr.Spec.WorkspaceName)
	if err != nil {
		log.Error(err, "failed to create draft")
		return false, err
	}

	// UpdateResources is a full replace — include all files to avoid data loss.
	resources["Kptfile"] = string(updatedKfBytes)
	log.Info("metadata sync writing resources", "resourceCount", len(resources))
	if err = draft.UpdateResources(ctx, resources, "metadata-sync"); err != nil {
		log.Error(err, "failed to write resources")
		return false, err
	}

	if err = r.ContentAccess.CloseDraft(ctx, repoKey, draft, 0); err != nil {
		log.Error(err, "failed to close draft")
		return false, err
	}

	log.V(3).Info("metadata synced to draft")
	return true, nil
}

// triggerRenderIfNeeded triggers a render cycle for packages that have already been rendered.
// For new (unrendered) packages, render will occur via sourceTrigger without annotation patching.
func (r *PackageRevisionReconciler) triggerRenderIfNeeded(ctx context.Context, pr *porchv1alpha2.PackageRevision) (*ctrl.Result, error) {
	log := log.FromContext(ctx)

	// Trigger render based on package state:
	// - Already-rendered packages: patch annotation to trigger render in next cycle via annotationTrigger
	// - New packages: skip annotation, rely on sourceTrigger (no requeue needed)
	// - Packages with no source operation (e.g. drafts migrated from v1alpha1): sourceTrigger
	//   never fires for them, so they must also be rendered via the annotation.
	if isRenderedTrue(pr) || !sourceRenderPending(pr) {
		if err := r.setRenderRequestAnnotation(ctx, pr); err != nil {
			log.Error(err, "failed to set render annotation")
			return nil, nil
		}
		log.Info("metadata updated in already-rendered draft, render queued via annotation")
		return &ctrl.Result{Requeue: true}, nil
	}

	log.Info("metadata synced to new package, render will trigger via sourceTrigger")
	return nil, nil
}

// sourceRenderPending reports whether a source or subpackage operation exists (or is
// about to be applied) whose completion will trigger a render via renderTrigger's
// source path.
func sourceRenderPending(pr *porchv1alpha2.PackageRevision) bool {
	return pr.Spec.Source != nil || pr.Status.CreationSource != "" || pr.Status.LastSubpackageOperationHash != ""
}

// applyPackageMetadataToKptfile applies labels and annotations to the Kptfile.
// spec.packageMetadata is the complete desired set, so omitted keys are removed.
func applyPackageMetadataToKptfile(kf *kptfilev1.KptFile, pr *porchv1alpha2.PackageRevision) bool {
	if pr.Spec.PackageMetadata == nil {
		return false
	}

	var labelsChanged bool
	kf.Labels, labelsChanged = applyMetadataMap(kf.Labels, pr.Spec.PackageMetadata.Labels)

	var annotationsChanged bool
	kf.Annotations, annotationsChanged = applyMetadataMap(kf.Annotations, pr.Spec.PackageMetadata.Annotations)

	return labelsChanged || annotationsChanged
}

// applyMetadataMap replaces current with desired, reporting whether it changed.
// nil desired means the client is not managing the map, so current is untouched;
// an empty non-nil map clears it. Matches v1alpha1 applyMapMetadata.
func applyMetadataMap(current, desired map[string]string) (map[string]string, bool) {
	if desired == nil || maps.Equal(current, desired) {
		return current, false
	}
	if len(desired) == 0 {
		return nil, true
	}
	return maps.Clone(desired), true
}

// setRenderRequestAnnotation triggers render by updating the render-request annotation with nanosecond precision.
func (r *PackageRevisionReconciler) setRenderRequestAnnotation(ctx context.Context, pr *porchv1alpha2.PackageRevision) error {
	// Capture original before mutation to generate a proper MergeFrom patch.
	original := pr.DeepCopy()

	if pr.Annotations == nil {
		pr.Annotations = make(map[string]string)
	}
	// Value just needs to differ from the previous one to trigger a reconcile.
	// Nanosecond precision avoids collisions on rapid successive updates; human-readable format aids debugging.
	pr.Annotations[porchv1alpha2.AnnotationRenderRequest] = metav1.Now().Format("2006-01-02T15:04:05.000000000Z07:00")
	return r.Patch(ctx, pr, client.MergeFrom(original))
}
