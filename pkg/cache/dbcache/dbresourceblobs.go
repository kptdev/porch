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

package dbcache

// Writing blobs for the resources table and the background sweep that removes blobs nothing references. The
// storage model itself lives in pkg/resourceblobs.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/kptdev/porch/pkg/resourceblobs"
	"k8s.io/klog/v2"
)

// resourceBlobTimings is set once when the DB cache starts, before any writes or sweeps.
var resourceBlobTimings = resourceblobs.DefaultTimings()

// resourceBlobReferrers is the set of tables the sweep checks; tests extend it.
var resourceBlobReferrers = resourceblobs.Referrers()

// upsertResourceBlobsInTx stores contents, given keyed by string(hash).
func upsertResourceBlobsInTx(ctx context.Context, tx *sql.Tx, blobs map[string]string) error {
	for _, stmt := range resourceblobs.UpsertStatements(blobs, resourceBlobTimings.TouchAfter()) {
		if _, err := tx.ExecContext(ctx, stmt.SQL, stmt.Args...); err != nil {
			return err
		}
	}
	return nil
}

// errResourceBlobSweepDBClosed is returned when the sweep runs while the database is closed.
var errResourceBlobSweepDBClosed = errors.New("database is not open")

// existingResourceBlobReferrers returns the referrer tables present in the schema, so a database without one of
// them (for example without the PRRStore tables) is still swept.
func existingResourceBlobReferrers(ctx context.Context, handler *DBHandler) ([]string, error) {
	rows, err := handler.db.Query(ctx, resourceblobs.ExistingReferrersSQL, resourceBlobReferrers)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var tables []string
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			return nil, err
		}
		tables = append(tables, t)
	}
	return tables, rows.Err()
}

// pkgRevResourceBlobsSweep deletes blobs that no referencing table uses and that are older than
// the sweep grace. Deleting package revisions removes their mapping rows but leaves the blobs, so this is what
// actually frees the storage. It is safe to run from several Porch processes at once.
//
// Each batch is one autocommit DELETE, so a sweep that is cancelled or whose process is killed loses nothing:
// PostgreSQL rolls back the batch in flight, earlier batches only removed blobs nothing used, and whatever is
// left is removed by the next sweep.
func pkgRevResourceBlobsSweep(ctx context.Context) (int64, error) {
	_, span := tracer.Start(ctx, "dbresourceblobs::pkgRevResourceBlobsSweep")
	defer span.End()

	handler := GetDB()
	if handler == nil {
		return 0, errResourceBlobSweepDBClosed
	}

	referrers, err := existingResourceBlobReferrers(ctx, handler)
	if err != nil {
		return 0, fmt.Errorf("pkgRevResourceBlobsSweep: list referrers: %w", err)
	}
	query := resourceblobs.SweepSQL(referrers)
	var total int64
	for {
		res, err := handler.db.Exec(ctx, query, resourceBlobTimings.Grace.Seconds(), resourceblobs.SweepBatch)
		if err != nil {
			return total, fmt.Errorf("pkgRevResourceBlobsSweep: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return total, fmt.Errorf("pkgRevResourceBlobsSweep: rows affected: %w", err)
		}
		total += n
		if n < resourceblobs.SweepBatch || ctx.Err() != nil {
			return total, ctx.Err()
		}
	}
}

// runResourceBlobSweeper sweeps unreferenced blobs every interval until ctx is cancelled. A failing, hanging or
// panicking sweep only affects that round; the sweeper keeps running so storage is still freed later.
func runResourceBlobSweeper(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			sweepResourceBlobsOnce(ctx, interval)
		}
	}
}

// sweepResourceBlobsOnce runs one sweep round, bounded by timeout so a statement stuck on a lock is cancelled
// rather than stalling every later round.
func sweepResourceBlobsOnce(ctx context.Context, timeout time.Duration) {
	defer func() {
		if r := recover(); r != nil {
			klog.Errorf("resource blob sweep panicked, will retry next interval: %v", r)
		}
	}()

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	n, err := pkgRevResourceBlobsSweep(ctx)
	switch {
	case errors.Is(err, errResourceBlobSweepDBClosed):
		klog.V(3).Info("resource blob sweep skipped: database is not open")
	case err != nil:
		klog.Warningf("resource blob sweep failed after removing %d blobs: %v", n, err)
	case n > 0:
		klog.V(3).Infof("resource blob sweep removed %d unreferenced blobs", n)
	}
}
