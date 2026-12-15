// Copyright 2025 The kpt Authors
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

package dbcache

import (
	"context"
	"fmt"

	"github.com/kptdev/porch/pkg/cache/repomap"
	cachetypes "github.com/kptdev/porch/pkg/cache/types"
	"github.com/kptdev/porch/pkg/renderscheduler"
)

var _ cachetypes.CacheFactory = &DBCacheFactory{}

type DBCacheFactory struct {
}

func (f *DBCacheFactory) NewCache(ctx context.Context, options cachetypes.CacheOptions, renderScheduler *renderscheduler.RenderScheduler) (cachetypes.Cache, error) {
	_, span := tracer.Start(ctx, "DbCacheFactory::NewCache")
	defer span.End()

	if err := OpenDB(ctx, options); err != nil {
		return nil, err
	}

	if err := backfillKptfileMeta(ctx); err != nil {
		return nil, fmt.Errorf("kptfile_status backfill failed: %w", err)
	}

	if err := backfillUpstreamRefName(ctx); err != nil {
		return nil, fmt.Errorf("upstream_ref_name backfill failed: %w", err)
	}

	// Package revision deletes remove file mappings only; this frees the file contents nothing references any more.
	// The caller's context may belong to a single request or reconcile, so the sweeper must outlive it.
	resourceBlobTimings = resourceBlobSweepTimingsFromEnv()
	go runResourceBlobSweeper(context.WithoutCancel(ctx), resourceBlobTimings.interval)

	if err := backfillDependents(ctx); err != nil {
		return nil, fmt.Errorf("dependents index backfill failed: %w", err)
	}

	return &dbCache{
		repositories:    repomap.SafeRepoMap{},
		options:         options,
		renderScheduler: renderScheduler,
	}, nil
}
