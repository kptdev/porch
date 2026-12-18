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

// finalizeDraftAndUpdateStatus commits the draft and records the completion marker that
// stops the committed git change from being replayed.
func (r *PackageRevisionReconciler) finalizeDraftAndUpdateStatus(
	ctx context.Context,
	pr *porchv1alpha2.PackageRevision,
	repoKey key.RepositoryKey,
	draft repository.PackageRevisionDraftSlim,
	resources map[string]string,
	creationSource string,
	subpackageOperationHash string) (*ctrl.Result, error) {
	operationType := creationSource
	if operationType == "" {
		operationType = subpackageOperationHash
	}

	if err := r.commitDraft(ctx, repoKey, draft, resources, operationType); err != nil {
		return r.requeueOrFailOperation(ctx, pr, operationType, err)
	}

	// Lock info for status; a failed read-back is filled in on a later reconcile.
	content, err := r.ContentAccess.GetPackageContent(ctx, repoKey, pr.Spec.PackageName, pr.Spec.WorkspaceName)
	if err != nil {
		log.FromContext(ctx).Error(err, "failed to read back package content after source execution", "name", pr.Name)
	}

	if err := r.updateStatusWithRetry(ctx, pr, content, creationSource, subpackageOperationHash,
		readyCondition(pr.Generation, metav1.ConditionFalse, porchv1alpha2.ReasonPending, "awaiting render")); err != nil {
		return r.handleCompletionNotConfirmed(ctx, pr, creationSource, subpackageOperationHash, operationType, err)
	}

	return r.requeueForRender(ctx, pr, operationType), nil
}

// commitDraft writes resources to the draft and closes it, committing the change to git.
func (r *PackageRevisionReconciler) commitDraft(ctx context.Context, repoKey key.RepositoryKey, draft repository.PackageRevisionDraftSlim, resources map[string]string, commitMessage string) error {
	if err := draft.UpdateResources(ctx, resources, commitMessage); err != nil {
		return pkgerrors.Wrapf(err, "update resources")
	}
	if err := r.ContentAccess.CloseDraft(ctx, repoKey, draft, 0); err != nil {
		return pkgerrors.Wrapf(err, "close draft")
	}
	return nil
}

// handleCompletionNotConfirmed handles a completion marker that didn't show up in the readback.
// The git change is already committed, so don't fail it. The cached readback often just lags
// the patch: requeue to re-confirm, and fail only past the deadline.
func (r *PackageRevisionReconciler) handleCompletionNotConfirmed(
	ctx context.Context,
	pr *porchv1alpha2.PackageRevision,
	creationSource, subpackageOperationHash, operationType string,
	err error) (*ctrl.Result, error) {
	log := log.FromContext(ctx)

	if pendingExpired(pr, r.Cfg.TransientErrorRetryDeadline) {
		log.Error(err, "completion-status confirmation still failing past deadline; marking failed",
			"name", pr.Name, "operation", operationType, "deadline", r.Cfg.TransientErrorRetryDeadline)
		return nil, r.setFailedConditionsAndLog(ctx, pr, operationType,
			pkgerrors.Wrap(err, "completion status not confirmed"))
	}
	r.updateStatus(ctx, pr, nil, creationSource, subpackageOperationHash,
		transientRetryCondition(pr, "awaiting completion-status confirmation"))
	log.V(4).Info("completion-status confirmation deferred; requeuing",
		"name", pr.Name, "operation", operationType, "retryAfter", reconciledRetryInterval)
	return &ctrl.Result{RequeueAfter: reconciledRetryInterval}, nil
}

// requeueForRender marks the package as awaiting render and requeues so render runs next.
func (r *PackageRevisionReconciler) requeueForRender(ctx context.Context, pr *porchv1alpha2.PackageRevision, operationType string) *ctrl.Result {
	log := log.FromContext(ctx)

	// Best effort: a dropped marker doesn't block render, which the requeue below retries.
	if err := r.updateRenderStatus(ctx, pr, "", "",
		renderedCondition(pr.Generation, metav1.ConditionUnknown, porchv1alpha2.ReasonPending, "awaiting render")); err != nil {
		log.Error(err, "failed to set Rendered=Unknown marker after draft close; render will be retried via requeue", "name", pr.Name)
	}

	// RequeueAfter, not Requeue: no watch event would wake a dropped requeue, leaving
	// the draft stuck "awaiting render".
	log.V(3).Info("source operation completed, draft closed; awaiting render",
		"name", pr.Name, "operation", operationType, "requeueAfter", reconciledRetryInterval)
	return &ctrl.Result{RequeueAfter: reconciledRetryInterval}
}

// requeueOrFailOperation requeues a source or subpackage operation whose repository is not
// in the cache yet, with the same deadline as the content read path. Any other error fails it.
// A requeue still returns err, so the step's telemetry records the failed attempt.
func (r *PackageRevisionReconciler) requeueOrFailOperation(ctx context.Context, pr *porchv1alpha2.PackageRevision, operationType string, err error) (*ctrl.Result, error) {
	if errors.Is(err, repository.ErrRepositoryNotFound) {
		if result := r.requeueOrFailRender(ctx, pr, err, operationType); result != nil {
			return result, err
		}
	}
	return nil, r.setFailedConditionsAndLog(ctx, pr, operationType, err)
}
