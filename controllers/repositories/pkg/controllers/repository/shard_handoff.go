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

	api "github.com/kptdev/porch/api/porchconfig/v1alpha1"
	"github.com/kptdev/porch/controllers/sharding"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// movedRepositoryRequests returns the repositories this shard gained or lost when the shard count changed
// from oldN to newN. A gained one is opened by its first reconcile; a lost one is released. Repositories
// whose owner is unchanged are not returned, so a re-shard costs work only for what moved.
func (r *RepositoryReconciler) movedRepositoryRequests(ctx context.Context, oldN, newN int) []reconcile.Request {
	logger := log.FromContext(ctx).WithName(r.Name())
	var repos api.RepositoryList
	if err := r.List(ctx, &repos); err != nil {
		logger.Error(err, "listing repositories after a shard-count change; moved repositories wait for their next event")
		return nil
	}
	moved := movedRepositories(r.Shard, repos.Items, oldN, newN)
	logger.Info("shard count changed; re-queueing moved repositories",
		"shardID", r.Shard.ShardID, "oldNumShards", oldN, "newNumShards", newN, "moved", len(moved), "total", len(repos.Items))
	reqs := make([]reconcile.Request, len(moved))
	for i, repo := range moved {
		reqs[i] = reconcile.Request{NamespacedName: types.NamespacedName{Namespace: repo.Namespace, Name: repo.Name}}
	}
	return reqs
}

// movedRepositories returns the repositories whose ownership by this shard differs between oldN and newN shards.
func movedRepositories(shard *sharding.Sharding, repos []api.Repository, oldN, newN int) []*api.Repository {
	var moved []*api.Repository
	for i := range repos {
		repo := &repos[i]
		if shard.OwnedAt(repo.Namespace, repo.Name, oldN) != shard.OwnedAt(repo.Namespace, repo.Name, newN) {
			moved = append(moved, repo)
		}
	}
	return moved
}

// releaseRepository drops this shard's handle for a repository another shard owns, freeing its git
// cache and memory. Stored data is untouched (EvictCachedRepository, not CloseRepository, which deletes
// it): the new owner reads it. Regaining the repository later opens it again as a cold start.
func (r *RepositoryReconciler) releaseRepository(ctx context.Context, repo *api.Repository) {
	r.coldStartRepos.Delete(repo.Namespace + "/" + repo.Name)
	if err := r.Cache.EvictCachedRepository(ctx, repo.Namespace, repo.Name); err != nil {
		log.FromContext(ctx).Error(err, "releasing repository now owned by another shard")
	}
}
