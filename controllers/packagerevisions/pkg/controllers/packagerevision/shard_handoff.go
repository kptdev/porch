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

	porchv1alpha2 "github.com/kptdev/porch/api/porch/v1alpha2"
	"github.com/kptdev/porch/controllers/sharding"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// gainedRevisionRequests returns the unsettled PackageRevisions of repositories this shard gained when the
// shard count changed from oldN to newN. Their old owner stops acting on them and nothing else wakes them
// here. Settled revisions are left alone: at tens of thousands of revisions, reconciling every one of a
// moved repository would read all their content for no change.
func (r *PackageRevisionReconciler) gainedRevisionRequests(ctx context.Context, oldN, newN int) []reconcile.Request {
	logger := log.FromContext(ctx).WithName(r.Name())
	var prs porchv1alpha2.PackageRevisionList
	if err := r.List(ctx, &prs); err != nil {
		logger.Error(err, "listing PackageRevisions after a shard-count change; gained revisions wait for their next event")
		return nil
	}
	gained := gainedUnsettledRevisions(r.Shard, prs.Items, oldN, newN)
	logger.Info("shard count changed; re-queueing unsettled PackageRevisions of gained repositories",
		"shardID", r.Shard.ShardID, "oldNumShards", oldN, "newNumShards", newN, "requeued", len(gained), "total", len(prs.Items))
	reqs := make([]reconcile.Request, len(gained))
	for i, pr := range gained {
		reqs[i] = reconcile.Request{NamespacedName: types.NamespacedName{Namespace: pr.Namespace, Name: pr.Name}}
	}
	return reqs
}

// gainedUnsettledRevisions returns the revisions whose repository this shard owns at newN but not at
// oldN, and that still have work to do.
func gainedUnsettledRevisions(shard *sharding.Sharding, prs []porchv1alpha2.PackageRevision, oldN, newN int) []*porchv1alpha2.PackageRevision {
	var gained []*porchv1alpha2.PackageRevision
	for i := range prs {
		pr := &prs[i]
		repo := pr.Spec.RepositoryName
		if shard.OwnedAt(pr.Namespace, repo, oldN) || !shard.OwnedAt(pr.Namespace, repo, newN) {
			continue
		}
		if !isSettled(pr) {
			gained = append(gained, pr)
		}
	}
	return gained
}

// isSettled reports whether the revision is Ready and Rendered for its current generation, being deleted
// aside; a revision being deleted still needs its finalizer handled.
func isSettled(pr *porchv1alpha2.PackageRevision) bool {
	if !pr.DeletionTimestamp.IsZero() {
		return false
	}
	for _, t := range []string{porchv1alpha2.ConditionReady, porchv1alpha2.ConditionRendered} {
		c := meta.FindStatusCondition(pr.Status.Conditions, t)
		if c == nil || c.Status != metav1.ConditionTrue || c.ObservedGeneration != pr.Generation {
			return false
		}
	}
	return true
}
