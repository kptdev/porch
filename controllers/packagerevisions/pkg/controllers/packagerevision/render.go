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
	"strings"
	"time"

	fnresult "github.com/kptdev/kpt/api/fnresult/v1"
	kptfilev1 "github.com/kptdev/kpt/api/kptfile/v1"
	"github.com/kptdev/kpt/pkg/kptfile/kptfileutil"
	"github.com/kptdev/porch/api/porch/key"
	porchv1alpha2 "github.com/kptdev/porch/api/porch/v1alpha2"
	"github.com/kptdev/porch/pkg/repository"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
)

// renderResult holds the output of a render operation.
type renderResult struct {
	resources map[string]string
	results   *fnresult.ResultList // per-function execution results; nil if no pipeline ran
	err       error                // pipeline failure; nil on success
}

// renderer renders a package's KRM function pipeline.
// If nil on the reconciler, rendering is skipped.
// The returned error is an infrastructure failure (cannot read/write FS).
// A pipeline failure is reported via renderResult.err.
type renderer interface {
	Render(ctx context.Context, resources map[string]string) (*renderResult, error)
}

// reconcileRender renders when the render-request annotation changed or a source or
// subpackage operation ran but Rendered != True. Returns (nil, nil) if no render is needed.
func (r *PackageRevisionReconciler) reconcileRender(ctx context.Context, pr *porchv1alpha2.PackageRevision, repoKey key.RepositoryKey) (*ctrl.Result, error) {
	if r.Renderer == nil {
		return nil, nil
	}

	requested, annotationTrigger, sourceTrigger := renderTrigger(pr)
	if !annotationTrigger && !sourceTrigger {
		if r.lifecycleMatchesCache(ctx, pr, repoKey) && shouldRefreshRenderedWithoutRender(pr) {
			// Best-effort: updateRenderStatus logs the failure.
			_ = r.refreshRenderedGeneration(ctx, pr)
		}
		return nil, nil
	}

	log := log.FromContext(ctx)
	// "render started" pairs with "awaiting render": a draft that logs the latter but
	// never the former had its requeue dropped — the stuck-draft signature.
	log.V(3).Info("render started", "name", pr.Name,
		"annotationTrigger", annotationTrigger, "sourceTrigger", sourceTrigger, "requested", requested)
	// Best-effort "rendering" marker; non-fatal since render writes the terminal condition.
	if !renderPendingFor(pr, requested) {
		_ = r.updateRenderStatus(ctx, pr, requested, "",
			renderedCondition(pr.Generation, metav1.ConditionUnknown, porchv1alpha2.ReasonPending, "rendering"),
		)
	}

	result, err := r.executeRender(ctx, pr, repoKey)
	if err != nil {
		return nil, err
	}
	if result != nil {
		return result, nil
	}

	observed := observedVersionAfterRender(requested, pr.Annotations)

	_, err = r.verifyResourcesAvailable(ctx, repoKey, pr)
	if err != nil {
		// Verification reads through the content cache, so a transient
		// propagation/backend failure after a successful write must be retried via
		// the bounded helper, not treated as a terminal render failure.
		if result := r.requeueOrFailRender(ctx, pr, err, "verify resources after render"); result != nil {
			return result, nil
		}
		log.Error(err, "resources not available after render - render verification failed", "name", pr.Name)
		r.setRenderFailed(ctx, pr, err)
		return nil, err
	}

	if err := r.updateRenderStatus(ctx, pr, "", observed,
		renderedCondition(pr.Generation, metav1.ConditionTrue, porchv1alpha2.ReasonRendered, ""),
	); err != nil {
		// Render succeeded but the terminal Rendered=True failed to persist; requeue
		// to retry, else it stays stuck at Rendered=Unknown with no watch event.
		log.Error(err, "failed to persist Rendered=True condition after render completion; requeuing to retry",
			"name", pr.Name, "retryAfter", reconciledRetryInterval)
		return &ctrl.Result{RequeueAfter: reconciledRetryInterval}, nil
	}
	log.V(3).Info("render completed successfully", "name", pr.Name)
	return nil, nil
}

func (r *PackageRevisionReconciler) lifecycleMatchesCache(ctx context.Context, pr *porchv1alpha2.PackageRevision, repoKey key.RepositoryKey) bool {
	if r.ContentAccess == nil {
		return true
	}

	var err error
	defer measurePkgRevGet(ctx, pr)(&err)

	content, err := r.ContentAccess.GetPackageContent(ctx, repoKey, pr.Spec.PackageName, pr.Spec.WorkspaceName)
	if err != nil {
		return false
	}
	return string(content.Lifecycle(ctx)) == string(pr.Spec.Lifecycle)
}

// renderTrigger determines if rendering is needed.
// Render only applies to Draft packages
// Returns the annotation value (requested), and which trigger fired.
func renderTrigger(pr *porchv1alpha2.PackageRevision) (requested string, annotation, source bool) {
	if pr.Spec.Lifecycle != porchv1alpha2.PackageRevisionLifecycleDraft {
		return "", false, false
	}
	requested = pr.Annotations[porchv1alpha2.AnnotationRenderRequest]
	annotation = requested != "" && requested != pr.Status.ObservedPrrResourceVersion
	// A source or subpackage operation changed the content; render until it succeeds.
	source = (pr.Status.CreationSource != "" || pr.Status.LastSubpackageOperationHash != "") && !isRenderedTrue(pr)
	return
}

// isRenderStale returns true if the annotation changed during render.
func isRenderStale(currentAnnotation, rendered string) bool {
	return currentAnnotation != rendered
}

// observedVersionAfterRender returns the value to set as observedPrrResourceVersion.
// Uses the annotation value if available, so the annotation trigger won't re-fire.
func observedVersionAfterRender(requested string, annotations map[string]string) string {
	if requested != "" {
		return requested
	}
	return annotations[porchv1alpha2.AnnotationRenderRequest]
}

// kptfileFromResources parses the Kptfile from an in-memory resource map.
// Returns a zero-value KptFile if no Kptfile is present.
func kptfileFromResources(resources map[string]string) (kptfilev1.KptFile, error) {
	kfString, ok := resources[kptfilev1.KptFileName]
	if !ok || kfString == "" {
		return kptfilev1.KptFile{}, nil
	}
	kf, err := kptfileutil.DecodeKptfile(strings.NewReader(kfString))
	if err != nil {
		return kptfilev1.KptFile{}, fmt.Errorf("error decoding Kptfile: %w", err)
	}
	return *kf, nil
}

func isRenderedTrue(pr *porchv1alpha2.PackageRevision) bool {
	for _, c := range pr.Status.Conditions {
		if c.Type == porchv1alpha2.ConditionRendered {
			return c.Status == metav1.ConditionTrue
		}
	}
	return false
}

// renderPendingFor reports whether Rendered already shows a pending render of requested at the current generation,
// e.g. the "awaiting render" marker left by a source operation, so the "rendering" marker would change only its message.
func renderPendingFor(pr *porchv1alpha2.PackageRevision, requested string) bool {
	if pr.Status.RenderingPrrResourceVersion != requested {
		return false
	}
	for _, c := range pr.Status.Conditions {
		if c.Type == porchv1alpha2.ConditionRendered {
			return c.Status == metav1.ConditionUnknown && c.Reason == porchv1alpha2.ReasonPending && c.ObservedGeneration == pr.Generation
		}
	}
	return false
}

// renderRequestSettled reports whether a render-request annotation has been applied (or none is pending).
func renderRequestSettled(pr *porchv1alpha2.PackageRevision) bool {
	requested := pr.Annotations[porchv1alpha2.AnnotationRenderRequest]
	if requested == "" {
		return true
	}
	return requested == pr.Status.ObservedPrrResourceVersion
}

// shouldRefreshRenderedWithoutRender guards refreshRenderedGeneration when no render runs this reconcile.
// Bumping observedGeneration while metadata sync or render is still pending makes waitForRendered pass early.
func shouldRefreshRenderedWithoutRender(pr *porchv1alpha2.PackageRevision) bool {
	if !renderRequestSettled(pr) {
		return false
	}
	if pr.Spec.Lifecycle == porchv1alpha2.PackageRevisionLifecycleDraft && pr.Spec.PackageMetadata != nil {
		return false
	}
	return true
}

// renderFailure returns the message of the Rendered condition and whether it is False.
func renderFailure(pr *porchv1alpha2.PackageRevision) (string, bool) {
	for _, c := range pr.Status.Conditions {
		if c.Type == porchv1alpha2.ConditionRendered {
			return c.Message, c.Status == metav1.ConditionFalse
		}
	}
	return "", false
}

// isPushOnRenderFailure returns true if the PR opts into persisting resources on render failure.
func isPushOnRenderFailure(pr *porchv1alpha2.PackageRevision) bool {
	return pr.Annotations[porchv1alpha2.PushOnFnRenderFailureKey] == porchv1alpha2.PushOnFnRenderFailureValue
}

// executeRender performs the render, handles failure/stale, and writes results.
func (r *PackageRevisionReconciler) executeRender(ctx context.Context, pr *porchv1alpha2.PackageRevision, repoKey key.RepositoryKey) (*ctrl.Result, error) {
	log := log.FromContext(ctx)

	var err error
	defer measurePkgRevResourcesUpdate(ctx, pr)(&err)

	// Capture the PRRStore version the render is based on, before reading the content.
	// The rendered result is written back only if this version is still current (see
	// writeRenderedResources), so a render based on content superseded by a concurrent
	// push/render cannot clobber the newer content. Taking the version first means a push
	// landing between the two reads makes the version older than the content, which the
	// write rejects; the other order would pair old content with the new version.
	baseVersion := r.prrResourceVersion(ctx, repoKey, pr.Spec.PackageName, pr.Spec.WorkspaceName)

	resources, err := r.readPackageResources(ctx, repoKey, pr.Spec.PackageName, pr.Spec.WorkspaceName)
	if err != nil {
		// Transient cache/git errors: requeue and retry. Non-transient errors are terminal.
		if result := r.requeueOrFailRender(ctx, pr, err, "read resources for render"); result != nil {
			return result, nil
		}
		r.setRenderFailed(ctx, pr, err)
		return nil, err
	}
	log.V(1).Info("read package resources", "count", len(resources))

	result, requeueResult, err := r.renderWithConcurrencyLimit(ctx, resources)
	if requeueResult != nil {
		log.Info("render concurrency limit reached, requeuing")
		return requeueResult, nil
	}
	if err != nil {
		r.setRenderFailed(ctx, pr, err)
		return nil, fmt.Errorf("render failed: %w", err)
	}

	requested := pr.Annotations[porchv1alpha2.AnnotationRenderRequest]
	stale, err := r.checkRenderStale(ctx, pr, requested)
	if err != nil {
		return nil, err
	} else if stale != nil {
		return stale, nil
	}

	if err = result.err; err != nil {
		// Match the gRPC code, not the text: a function's own failure message can contain anything.
		if status.Code(err) == codes.Unavailable {
			if retry := r.requeueUntilDeadline(ctx, pr, err, "render pipeline", "awaiting function runner"); retry != nil {
				retry.RequeueAfter = r.Cfg.RenderRequeueDelay.Duration
				return retry, nil
			}
		}
		log.Error(result.err, "render pipeline failed", "fnResults", result.results)
		if isPushOnRenderFailure(pr) {
			log.Info("persisting partial resources (push-on-render-failure)")
			r.persistAndSyncKptfile(ctx, pr, repoKey, result.resources, baseVersion)
		}
		r.setRenderFailed(ctx, pr, result.err)
		return nil, fmt.Errorf("render pipeline failed: %w", result.err)
	}

	conflict, err := r.writeRenderedResources(ctx, repoKey, pr.Spec.PackageName, pr.Spec.WorkspaceName, result.resources, baseVersion)
	if err != nil {
		// Transient write errors: requeue and retry. Render already succeeded.
		if result := r.requeueOrFailRender(ctx, pr, err, "write rendered resources"); result != nil {
			return result, nil
		}
		r.setRenderFailed(ctx, pr, err)
		return nil, err
	}
	if conflict {
		// A concurrent push/render advanced the content after this render read it;
		// discard this stale result and requeue so the latest content is rendered.
		log.Info("rendered content superseded by a newer version, requeuing", "name", pr.Name)
		return &ctrl.Result{Requeue: true}, nil
	}
	log.V(1).Info("rendered resources written")
	r.syncKptfileFields(ctx, pr, result.resources, repoKey)
	log.Info("render complete")
	return nil, nil
}

// requeueOrFailRender: if error is transient and within deadline, requeue to retry.
// Otherwise, return nil (treat as terminal failure). Prevents infinite retries by
// escalating persistent transient errors to terminal failures after deadline.
func (r *PackageRevisionReconciler) requeueOrFailRender(ctx context.Context, pr *porchv1alpha2.PackageRevision, err error, op string) *ctrl.Result {
	if !repository.IsTransientError(err) {
		return nil
	}
	return r.requeueUntilDeadline(ctx, pr, err, op, "awaiting content")
}

// requeueUntilDeadline marks the render pending with message and requeues it, or returns nil
// once transient errors have persisted past the deadline.
func (r *PackageRevisionReconciler) requeueUntilDeadline(ctx context.Context, pr *porchv1alpha2.PackageRevision, err error, op, message string) *ctrl.Result {
	log := log.FromContext(ctx)
	if pendingExpired(pr, r.Cfg.TransientErrorRetryDeadline) {
		log.Error(err, "transient error persisted past deadline; failing",
			"op", op, "deadline", r.Cfg.TransientErrorRetryDeadline)
		return nil
	}
	r.updateStatus(ctx, pr, nil, "", "", transientRetryCondition(pr, err.Error()))
	_ = r.updateRenderStatus(ctx, pr, pr.Status.RenderingPrrResourceVersion, "",
		renderedCondition(pr.Generation, metav1.ConditionUnknown, porchv1alpha2.ReasonPending, message))
	log.V(3).Info("transient error; requeuing", "op", op, "error", err.Error())
	return &ctrl.Result{RequeueAfter: reconciledRetryInterval}
}

func (r *PackageRevisionReconciler) renderWithConcurrencyLimit(ctx context.Context, resources map[string]string) (*renderResult, *ctrl.Result, error) {
	if r.renderLimiter != nil {
		select {
		case r.renderLimiter <- struct{}{}:
			defer func() { <-r.renderLimiter }()
		default:
			return nil, &ctrl.Result{RequeueAfter: r.Cfg.RenderRequeueDelay.Duration}, nil
		}
	}
	result, err := r.Renderer.Render(ctx, resources)
	return result, nil, err
}

func (r *PackageRevisionReconciler) checkRenderStale(ctx context.Context, pr *porchv1alpha2.PackageRevision, rendered string) (*ctrl.Result, error) {
	var current porchv1alpha2.PackageRevision
	if err := r.apiReader.Get(ctx, client.ObjectKeyFromObject(pr), &current); err != nil {
		return nil, fmt.Errorf("re-read PR after render: %w", err)
	}
	if isRenderStale(current.Annotations[porchv1alpha2.AnnotationRenderRequest], rendered) {
		log.FromContext(ctx).Info("render stale, requeuing", "rendered", rendered,
			"current", current.Annotations[porchv1alpha2.AnnotationRenderRequest])
		return &ctrl.Result{RequeueAfter: reconciledRetryInterval}, nil
	}
	return nil, nil
}

// persistAndSyncKptfile is a best-effort write of partial render output. It uses the
// version the render was based on, like a complete render: output computed from content
// that a push has since superseded is discarded, and its Kptfile fields are not synced.
func (r *PackageRevisionReconciler) persistAndSyncKptfile(ctx context.Context, pr *porchv1alpha2.PackageRevision, repoKey key.RepositoryKey, resources map[string]string, baseVersion string) {
	conflict, err := r.writeRenderedResources(ctx, repoKey, pr.Spec.PackageName, pr.Spec.WorkspaceName, resources, baseVersion)
	if err != nil {
		log.FromContext(ctx).Error(err, "failed to write resources")
		return
	}
	if conflict {
		log.FromContext(ctx).Info("partial render output superseded by a newer version; discarding", "name", pr.Name)
		return
	}
	r.syncKptfileFields(ctx, pr, resources, repoKey)
}

func (r *PackageRevisionReconciler) syncKptfileFields(ctx context.Context, pr *porchv1alpha2.PackageRevision, renderedResources map[string]string, repoKey key.RepositoryKey) {
	log := log.FromContext(ctx)

	// Parse Kptfile from rendered resources
	kf, err := kptfileFromResources(renderedResources)
	if err != nil {
		log.Error(err, "failed to parse Kptfile for CRD sync")
		return
	}

	// All packages must have a Kptfile (enforced by git layer during package creation).
	if kf.Kind == "" {
		log.Error(nil, "Kptfile missing from rendered resources")
		return
	}

	r.updateKptfileFields(ctx, pr, kf)
}

// readPackageResources reads a package revision's current resources via the
// content facade (PRRStore-backed), so pushes and renders are reflected.
func (r *PackageRevisionReconciler) readPackageResources(ctx context.Context, repoKey key.RepositoryKey, pkg, workspace string) (map[string]string, error) {
	content, err := r.ContentAccess.GetPackageContent(ctx, repoKey, pkg, workspace)
	if err != nil {
		return nil, fmt.Errorf("get content for render: %w", err)
	}
	resources, err := content.GetResourceContents(ctx)
	if err != nil {
		return nil, fmt.Errorf("read resources for render: %w", err)
	}
	return resources, nil
}

func (r *PackageRevisionReconciler) prrStoreKey(repoKey key.RepositoryKey, pkg, workspace string) key.PackageRevisionKey {
	path, pkgName := key.SplitPackagePathName(pkg)
	return key.PackageRevisionKey{
		PkgKey: key.PackageKey{
			RepoKey: repoKey,
			Path:    path,
			Package: pkgName,
		},
		WorkspaceName: workspace,
	}
}

// prrResourceVersion returns the current PRRStore resourceVersion for a package
// revision, or "" if PRRStore is unavailable or has no entry.
func (r *PackageRevisionReconciler) prrResourceVersion(ctx context.Context, repoKey key.RepositoryKey, pkg, workspace string) string {
	v, err := r.PRRStore.GetResourceVersion(ctx, r.prrStoreKey(repoKey, pkg, workspace))
	if err != nil {
		log.FromContext(ctx).V(2).Info("failed to read PRRStore resource version; proceeding without CAS guard", "error", err.Error())
		return ""
	}
	return v
}

// writeRenderedResources persists rendered output to PRRStore via compare-and-swap
// on baseVersion (the version the render was based on): if the content was
// superseded since, it returns conflict=true without writing so a stale render
// cannot clobber newer content.
func (r *PackageRevisionReconciler) writeRenderedResources(ctx context.Context, repoKey key.RepositoryKey, pkg, workspace string, resources map[string]string, baseVersion string) (conflict bool, err error) {
	prKey := r.prrStoreKey(repoKey, pkg, workspace)
	_, conflict, err = r.PRRStore.WriteResourcesIfUnchanged(ctx, prKey, resources, baseVersion)
	if err != nil {
		return false, fmt.Errorf("write rendered resources to PRRStore: %w", err)
	}
	return conflict, nil
}

// renderRequestChanged fires when the render-request annotation changes.
func renderRequestChanged() predicate.Predicate {
	return predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldVal := e.ObjectOld.GetAnnotations()[porchv1alpha2.AnnotationRenderRequest]
			newVal := e.ObjectNew.GetAnnotations()[porchv1alpha2.AnnotationRenderRequest]
			return oldVal != newVal
		},
	}
}

// validateRenderStateBeforePublish verifies render is complete and succeeded before publishing.
// Second layer of defense against rendering races; webhook provides first layer.
// current is the lifecycle the package has now.
func (r *PackageRevisionReconciler) validateRenderStateBeforePublish(pr *porchv1alpha2.PackageRevision, current porchv1alpha2.PackageRevisionLifecycle) error {
	// No render operation in progress
	if pr.Status.RenderingPrrResourceVersion != "" {
		return fmt.Errorf("render in progress")
	}

	// Render result matches current content
	observed := pr.Status.ObservedPrrResourceVersion
	requested := ""
	if pr.Annotations != nil {
		requested = pr.Annotations[porchv1alpha2.AnnotationRenderRequest]
	}

	if observed != requested {
		return fmt.Errorf("render not yet observed (observed=%q, requested=%q)", observed, requested)
	}

	// Last render failed. setRenderFailed also records the request as observed,
	// so the version check above does not catch this.
	// Only gates Draft and Proposed: a package that is already published
	// (DeletionProposed -> Published) keeps the render state it was published with.
	if current == porchv1alpha2.PackageRevisionLifecycleDraft || current == porchv1alpha2.PackageRevisionLifecycleProposed {
		if message, failed := renderFailure(pr); failed {
			return fmt.Errorf("render failed: %s", message)
		}
	}

	return nil
}

// verifyResourcesAvailable checks that resources are queryable after render.
// Resources are durably saved at this point (writeRenderedResources completed).
// We verify queryability to ensure Ready=True means PRR queries will succeed.
// This protects the race condition where clients see Ready=True but get "not found".
func (r *PackageRevisionReconciler) verifyResourcesAvailable(ctx context.Context, repoKey key.RepositoryKey, pr *porchv1alpha2.PackageRevision) (map[string]string, error) {
	log := log.FromContext(ctx)

	// Retry loop: resources should be available shortly after being written.
	// We do conservative retries to handle cache propagation delays.
	// Strategy: 1 immediate attempt + 2 retries with context-aware backoff.
	// Retry delays: 0ms (immediate), 100ms, 500ms.
	// Worst-case latency: ~600ms sleep budget + cache operations, which handles cache lag without excessive latency.
	retryDelays := []time.Duration{0, 100 * time.Millisecond, 500 * time.Millisecond}
	maxRetries := len(retryDelays) - 1

	var err error
	defer measurePkgRevResourcesGet(ctx, pr)(&err)

	for attempt := 0; attempt < len(retryDelays); attempt++ {
		if attempt > 0 {
			// Use context-aware wait instead of time.Sleep to respect cancellation
			// and allow graceful shutdown/timeout handling.
			select {
			case <-time.After(retryDelays[attempt]):
				// Delay completed, continue to next attempt
			case <-ctx.Done():
				err = fmt.Errorf("context canceled during resource verification: %w", ctx.Err())
				return nil, err
			}
		}

		var content repository.PackageContent
		content, err = r.ContentAccess.GetPackageContent(ctx, repoKey, pr.Spec.PackageName, pr.Spec.WorkspaceName)
		if err != nil {
			if attempt < maxRetries {
				log.V(2).Info("package not accessible in cache, retrying", "attempt", attempt+1, "error", err)
				continue
			}
			return nil, fmt.Errorf("package not accessible in cache after render (after %d attempts): %w", len(retryDelays), err)
		}

		// Lightweight verification: package is queryable.
		// Full resource materialization happens only once after verification succeeds.
		if attempt > 0 {
			log.V(2).Info("resources queryable after render", "retriesNeeded", attempt)
		}

		// Load and return full resources
		var resources map[string]string
		resources, err = content.GetResourceContents(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to load resources after verification: %w", err)
		}

		if len(resources) == 0 {
			err = fmt.Errorf("no resources found after render - package is empty after rendering")
			return nil, err
		}

		return resources, nil
	}

	// Should not reach here
	err = fmt.Errorf("verification loop exited unexpectedly")
	return nil, err
}
