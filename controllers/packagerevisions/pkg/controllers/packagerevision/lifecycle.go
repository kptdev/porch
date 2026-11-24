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
	"time"

	"github.com/kptdev/porch/api/porch/key"
	porchv1alpha2 "github.com/kptdev/porch/api/porch/v1alpha2"
	"github.com/kptdev/porch/pkg/lifecycle"
	"github.com/kptdev/porch/pkg/repository"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

func (r *PackageRevisionReconciler) reconcileLifecycle(ctx context.Context, pr *porchv1alpha2.PackageRevision, repoKey key.RepositoryKey) (ctrl.Result, error) {
	log := log.FromContext(ctx)
	desiredLifecycle := pr.Spec.Lifecycle

	content, currentLifecycle, err := r.getMeasuredPackageContent(ctx, pr, repoKey)
	if err != nil {
		return r.handleContentReadError(ctx, pr, err), nil
	}

	if lifecycleMatches(string(currentLifecycle), string(desiredLifecycle)) {
		return r.reconcileLifecycleInSync(ctx, pr, repoKey, content), nil
	}

	// Webhook validates each API update; here we sync Git/cache toward spec, one allowed hop per reconcile.
	next, err := lifecycle.NextTransitionToward(r.GCfg.LifecyclePolicy, string(currentLifecycle), string(desiredLifecycle))
	if err != nil {
		log.Info("lifecycle sync toward spec rejected", "name", pr.Name, "current", currentLifecycle, "desired", desiredLifecycle, "reason", err.Error())
		r.updateStatus(ctx, pr, content, "", "", readyCondition(pr.Generation, metav1.ConditionFalse, porchv1alpha2.ReasonFailed, err.Error()))
		return ctrl.Result{}, nil
	}

	// Render race guard: prevent proposing/publishing while render is incomplete or failed.
	// Checks the next hop, since a coalesced spec (e.g. Draft to DeletionProposed) passes through both.
	if next == string(porchv1alpha2.PackageRevisionLifecyclePublished) ||
		next == string(porchv1alpha2.PackageRevisionLifecycleProposed) {
		if err := r.validateRenderStateBeforePublish(pr, currentLifecycle); err != nil {
			log.Info("lifecycle transition blocked by render guard", "name", pr.Name, "reason", err.Error())
			r.updateStatus(ctx, pr, content, "", "", readyCondition(pr.Generation, metav1.ConditionFalse, porchv1alpha2.ReasonPending, err.Error()))
			return ctrl.Result{RequeueAfter: reconciledRetryInterval}, nil
		}
	}

	log.Info("lifecycle transition", "name", pr.Name, "current", currentLifecycle, "next", next, "desired", desiredLifecycle)

	defer measureLifecycleUpdate(ctx, pr, currentLifecycle, desiredLifecycle)(&err)

	// Advance the backend one allowed hop per reconcile (next).
	updated, err := r.ContentAccess.UpdateLifecycle(ctx, repoKey, pr.Spec.PackageName, pr.Spec.WorkspaceName, next)
	if err != nil {
		return r.handleLifecycleUpdateError(ctx, pr, err), nil
	}

	if next != string(desiredLifecycle) {
		r.updateStatus(ctx, pr, updated, "", "", readyCondition(pr.Generation, metav1.ConditionFalse, porchv1alpha2.ReasonPending,
			fmt.Sprintf("advancing lifecycle toward %s", desiredLifecycle)))
		return ctrl.Result{RequeueAfter: reconciledRetryInterval}, nil
	}

	statusErr := r.tryUpdateStatus(ctx, pr, updated, "", "", readyCondition(pr.Generation, metav1.ConditionTrue, porchv1alpha2.ReasonReady, ""))
	if statusErr != nil {
		log.Error(statusErr, "failed to apply status")
	}
	refreshErr := r.refreshRenderedGeneration(ctx, pr)

	if porchv1alpha2.LifecycleIsPublished(desiredLifecycle) {
		// Seed the revision just assigned so labeling and the main CR run now.
		pr.Status.Revision = updated.Key().Revision
		if result := r.reconcilePublished(ctx, pr, repoKey); !result.IsZero() {
			return result, nil
		}
		// One follow-up pass (the in-sync path) rechecks latest-revision labels against
		// concurrently published siblings, and retries any status write that failed here.
		return ctrl.Result{RequeueAfter: reconciledRetryInterval}, nil
	}

	return requeueOnStatusError(statusErr, refreshErr), nil
}

// requeueOnStatusError requeues with backoff when a status write failed; status-only
// changes are filtered from the watch, so nothing else would retry it.
func requeueOnStatusError(errs ...error) ctrl.Result {
	for _, err := range errs {
		if err != nil {
			return ctrl.Result{RequeueAfter: reconciledRetryInterval}
		}
	}
	return ctrl.Result{}
}

// lifecycleMatches reports whether the content's lifecycle already satisfies the desired
// one. Published and DeletionProposed are not distinguished in the content.
func lifecycleMatches(current, desired string) bool {
	return current == desired ||
		(porchv1alpha2.LifecycleIsPublished(porchv1alpha2.PackageRevisionLifecycle(current)) &&
			porchv1alpha2.LifecycleIsPublished(porchv1alpha2.PackageRevisionLifecycle(desired)))
}

// reconcilePublished sets the latest-revision labels and, for the latest revision, refreshes the main CR.
// Returns a non-zero result when a step failed and should be retried.
func (r *PackageRevisionReconciler) reconcilePublished(ctx context.Context, pr *porchv1alpha2.PackageRevision, repoKey key.RepositoryKey) ctrl.Result {
	log := log.FromContext(ctx)
	latestName, err := r.updateLatestRevisionLabels(ctx, pr)
	if err != nil {
		log.V(2).Info("latest-revision update deferred; requeuing", "name", pr.Name, "reason", err.Error())
		return ctrl.Result{RequeueAfter: reconciledRetryInterval}
	}
	// Only the latest published revision refreshes the main CR; refreshing from a
	// non-latest one (e.g. v1 after v2) would overwrite main's HEAD-tracking status.
	if pr.Name == latestName {
		if err := r.createMainPackageRevision(ctx, pr, repoKey); err != nil {
			log.Error(err, "failed to create/update main PackageRevision", "name", pr.Name)
			return ctrl.Result{RequeueAfter: reconciledRetryInterval}
		}
	}
	return ctrl.Result{}
}

// getMeasuredPackageContent reads the package content from the cache, recording the read
// as a PackageRevision GET, and returns it with its current lifecycle.
func (r *PackageRevisionReconciler) getMeasuredPackageContent(ctx context.Context, pr *porchv1alpha2.PackageRevision, repoKey key.RepositoryKey) (repository.PackageContent, porchv1alpha2.PackageRevisionLifecycle, error) {
	var err error
	defer measurePkgRevGet(ctx, pr)(&err)

	content, err := r.ContentAccess.GetPackageContent(ctx, repoKey, pr.Spec.PackageName, pr.Spec.WorkspaceName)
	if err != nil {
		return nil, "", err
	}

	return content, porchv1alpha2.PackageRevisionLifecycle(content.Lifecycle(ctx)), nil
}

// handleContentReadError records the outcome of a failed package content read in the status
// and returns the result the reconcile should return.
func (r *PackageRevisionReconciler) handleContentReadError(ctx context.Context, pr *porchv1alpha2.PackageRevision, err error) ctrl.Result {
	log := log.FromContext(ctx)

	// Non-transient errors (e.g. a malformed package key) are terminal: fail
	// immediately rather than requeuing Pending for the whole deadline.
	if !repository.IsTransientError(err) {
		log.Error(err, "failed to get package content", "name", pr.Name)
		r.updateStatus(ctx, pr, nil, "", "", readyCondition(pr.Generation, metav1.ConditionFalse, porchv1alpha2.ReasonFailed, err.Error()))
		return ctrl.Result{}
	}
	// Transient (e.g. cache not yet populated after a restart): requeue to
	// self-heal, but escalate to terminal Failed once the transient-retry
	// streak passes the deadline.
	elapsedPending := time.Since(pendingSince(pr))
	if pendingExpired(pr, r.Cfg.TransientErrorRetryDeadline) {
		log.Error(err, "failed to get package content; giving up after deadline",
			"deadline", r.Cfg.TransientErrorRetryDeadline, "elapsed", elapsedPending, "name", pr.Name)
		r.updateStatus(ctx, pr, nil, "", "", readyCondition(pr.Generation, metav1.ConditionFalse, porchv1alpha2.ReasonFailed, err.Error()))
		return ctrl.Result{}
	}
	remainingDeadline := r.Cfg.TransientErrorRetryDeadline.Duration - elapsedPending
	log.Error(err, "failed to get package content; requeuing",
		"name", pr.Name, "elapsedPending", elapsedPending, "remainingDeadline", remainingDeadline,
		"retryAfter", reconciledRetryInterval)
	r.updateStatus(ctx, pr, nil, "", "", transientRetryCondition(pr, err.Error()))
	return ctrl.Result{RequeueAfter: reconciledRetryInterval}
}

// handleLifecycleUpdateError records the outcome of a failed lifecycle transition in the
// status and returns the result the reconcile should return.
//
// Transient git/cache failures (e.g. connection reset) stay Pending and requeue until they
// recover or the deadline is hit; genuine failures are terminal and stop requeuing.
func (r *PackageRevisionReconciler) handleLifecycleUpdateError(ctx context.Context, pr *porchv1alpha2.PackageRevision, err error) ctrl.Result {
	log := log.FromContext(ctx)

	if repository.IsTransientError(err) && !pendingExpired(pr, r.Cfg.TransientErrorRetryDeadline) {
		log.Error(err, "lifecycle transition failed; requeuing", "name", pr.Name, "retryAfter", reconciledRetryInterval)
		r.updateStatus(ctx, pr, nil, "", "", transientRetryCondition(pr, err.Error()))
		return ctrl.Result{RequeueAfter: reconciledRetryInterval}
	}
	log.Error(err, "lifecycle transition failed", "name", pr.Name)
	r.updateStatus(ctx, pr, nil, "", "", readyCondition(pr.Generation, metav1.ConditionFalse, porchv1alpha2.ReasonFailed, err.Error()))
	return ctrl.Result{}
}

// reconcileLifecycleInSync handles a package whose cached lifecycle already matches
// spec.lifecycle: it reports Ready and converges the latest-revision label and main CR.
func (r *PackageRevisionReconciler) reconcileLifecycleInSync(ctx context.Context, pr *porchv1alpha2.PackageRevision, repoKey key.RepositoryKey, content repository.PackageContent) ctrl.Result {
	log := log.FromContext(ctx)
	desiredLifecycle := pr.Spec.Lifecycle

	statusErr := r.tryUpdateStatus(ctx, pr, content, "", "", readyCondition(pr.Generation, metav1.ConditionTrue, porchv1alpha2.ReasonReady, ""))
	if statusErr != nil {
		log.Error(statusErr, "failed to apply status")
	}
	// The main placeholder (Revision -1) must not drive latest labeling or the
	// main CR — only numbered published revisions do.
	if porchv1alpha2.LifecycleIsPublished(desiredLifecycle) && pr.Status.Revision != -1 {
		if result := r.reconcilePublished(ctx, pr, repoKey); !result.IsZero() {
			return result
		}
	}
	refreshErr := r.refreshRenderedGeneration(ctx, pr)
	return requeueOnStatusError(statusErr, refreshErr)
}
