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

	"github.com/kptdev/porch/api/porch/key"
	porchv1alpha2 "github.com/kptdev/porch/api/porch/v1alpha2"
	"github.com/kptdev/porch/pkg/repository"
	pkgerrors "github.com/pkg/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

type prResourceOperation func(context.Context, *porchv1alpha2.PackageRevision) (map[string]string, error)

var noOp = func(context.Context, *porchv1alpha2.PackageRevision) (map[string]string, error) { return nil, nil }

// finalizeDraftAndUpdateStatus updates resources, closes the draft, and persists
// status. If the completion marker can't be confirmed, it requeues (bounded by
// transientErrorRetryDeadline) rather than replaying the already-committed git
// mutation with stale completion state, escalating to a terminal failure only once
// the deadline elapses.
func (r *PackageRevisionReconciler) finalizeDraftAndUpdateStatus(
	ctx context.Context,
	pr *porchv1alpha2.PackageRevision,
	repoKey key.RepositoryKey,
	draft repository.PackageRevisionDraftSlim,
	resources map[string]string,
	creationSource string,
	subpackageOperationHash string) (*ctrl.Result, error) {
	log := log.FromContext(ctx)

	operationType := creationSource
	if operationType == "" {
		operationType = subpackageOperationHash
	}
	if err := draft.UpdateResources(ctx, resources, operationType); err != nil {
		return nil, r.setFailedConditionsAndLog(ctx, pr, operationType, pkgerrors.Wrapf(err, "update resources"))
	}

	if err := r.ContentCache.CloseDraft(ctx, repoKey, draft, 0); err != nil {
		return nil, r.setFailedConditionsAndLog(ctx, pr, operationType, pkgerrors.Wrapf(err, "close draft"))
	}

	// Read back the created package to get lock info for status.
	content, err := r.ContentCache.GetPackageContent(ctx, repoKey, pr.Spec.PackageName, pr.Spec.WorkspaceName)
	if err != nil {
		log.Error(err, "failed to read back package content after source execution", "name", pr.Name)
	}

	// Persist completion markers (CreationSource / LastSubpackageOperationHash) with
	// retry. These are the idempotency guards that prevent the committed git mutation
	// from being replayed on the next reconcile. A transient patch failure must not
	// cause a requeue with stale state.
	if err := r.updateStatusWithRetry(ctx, pr, content, creationSource, subpackageOperationHash,
		readyCondition(pr.Generation, metav1.ConditionFalse, porchv1alpha2.ReasonPending, "awaiting render")); err != nil {
		// The git mutation already committed but the idempotency marker
		// (CreationSource / hash) couldn't be confirmed within the in-reconcile
		// readback window. Under load the SSA patch often DID land and only the
		// cached read lagged, so this is a transient condition — requeue to
		// re-confirm (reconcileSource/reconcileSubpackageOperation is idempotent and
		// skips once the marker is visible) rather than failing a good operation.
		// Only escalate to a terminal failure once the Pending streak exceeds
		// transientErrorRetryDeadline, matching the content-lookup/lifecycle paths.
		if pendingExpired(pr, r.TransientErrorRetryDeadline) {
			log.Error(err, "completion-status confirmation still failing past deadline; marking failed",
				"name", pr.Name, "operation", operationType, "deadline", r.TransientErrorRetryDeadline)
			return nil, r.setFailedConditionsAndLog(ctx, pr, operationType,
				pkgerrors.Wrap(err, "completion status not confirmed"))
		}
		// Preserve the first transient-retry time so the deadline measures elapsed failure time.
		cond := readyCondition(pr.Generation, metav1.ConditionFalse, transientRetryReasonInternal,
			"awaiting completion-status confirmation")
		if t := pendingSince(pr); !t.IsZero() {
			cond.LastTransitionTime = metav1.NewTime(t)
		}
		r.updateStatus(ctx, pr, nil, creationSource, subpackageOperationHash, cond)
		log.V(4).Info("completion-status confirmation deferred; requeuing",
			"name", pr.Name, "operation", operationType, "retryAfter", reconciledRetryInterval)
		return &ctrl.Result{RequeueAfter: reconciledRetryInterval}, nil
	}
	// Best-effort Rendered=Unknown marker: a dropped marker doesn't block recovery
	// since the source trigger still fires and the requeue below retries render.
	if err := r.updateRenderStatus(ctx, pr, "", "",
		renderedCondition(pr.Generation, metav1.ConditionUnknown, porchv1alpha2.ReasonPending, "awaiting render")); err != nil {
		log.Error(err, "failed to set Rendered=Unknown marker after draft close; render will be retried via requeue", "name", pr.Name)
	}

	// RequeueAfter (not a bare Requeue) so render is reliably retried: with
	// observedGeneration == generation no watch event will wake a dropped requeue,
	// which would leave the draft stuck "awaiting render". The follow-up is idempotent.
	result := ctrl.Result{RequeueAfter: reconciledRetryInterval}
	// Requeue to run render. Absence of "render started" log indicates stuck draft.
	log.V(3).Info("source operation completed, draft closed; awaiting render",
		"name", pr.Name, "operation", operationType, "requeueAfter", reconciledRetryInterval)
	return &result, nil
}

// requeueOrFailSource requeues a source step whose repository is not in the
// cache yet, with the same deadline as the content read path. Any other error fails it.
func (r *PackageRevisionReconciler) requeueOrFailSource(ctx context.Context, pr *porchv1alpha2.PackageRevision, operationType string, err error) (*ctrl.Result, error) {
	if errors.Is(err, repository.ErrRepositoryNotFound) {
		if result := r.requeueOrFailRender(ctx, pr, err, operationType); result != nil {
			return result, nil
		}
	}
	return nil, r.setFailedConditionsAndLog(ctx, pr, operationType, err)
}
