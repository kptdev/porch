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

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	kptfile "github.com/kptdev/kpt/api/kptfile/v1"
	"github.com/kptdev/porch/api/porch/key"
	"github.com/kptdev/porch/pkg/dependents"
	"k8s.io/klog/v2"
)

// mainRevision is the main placeholder's revision; it is never indexed.
const mainRevision = -1

// dbtxAdapter gives dbSQLInterface the database/sql method names of dependents.DBTX.
type dbtxAdapter struct {
	db dbSQLInterface
}

var _ dependents.DBTX = dbtxAdapter{}

func (d dbtxAdapter) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return d.db.Exec(ctx, query, args...)
}

func (d dbtxAdapter) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return d.db.Query(ctx, query, args...)
}

// indexDependents replaces a revision's index rows from its resources. tx must be the content
// write's transaction, holding dependents.Lock for the revision.
func indexDependents(ctx context.Context, tx dependents.DBTX, prk key.PackageRevisionKey, resources map[string]string) error {
	var result dependents.Result
	if prk.Revision != mainRevision {
		var scanErr error
		result, scanErr = dependents.Scan(resources)
		if scanErr != nil {
			klog.Warningf("indexDependents: unreadable Kptfiles in %+v keep their previous index rows: %v", prk, scanErr)
		}
	}

	if err := dependents.Replace(ctx, tx, dependents.SourceV1Alpha1, prk.K8SNS(), prk.K8SName(),
		result.Upstreams, result.Unreadable); err != nil {
		return fmt.Errorf("indexing dependents of %+v: %w", prk, err)
	}
	return nil
}

// findIndexedUpstreamRefs adds the dependents the index lists for prName.
func findIndexedUpstreamRefs(ctx context.Context, namespace, prName string, refs *downstreamRefs) error {
	found, err := dependents.Find(ctx, dbtxAdapter{db: GetDB().db}, dependents.LegacyLiveness(), namespace, prName, refs.limit)
	if err != nil {
		return err
	}
	for _, d := range found {
		refs.add(d.Name, d.Path)
	}
	return nil
}

const (
	// dependentsExtractorVersion: bump when dependents.Scan changes, to rebuild the index on start.
	dependentsExtractorVersion = "1"

	dependentsStateKey = "extractor_version." + dependents.SourceV1Alpha1

	// dependentsBackfillLock serialises backfills; porch-server and the repository controller both run one.
	dependentsBackfillLock = 7_130_119_001
)

// dependentsBackfillBatchSize is the number of revisions per backfill transaction.
var dependentsBackfillBatchSize = 200

const kptfileResourceFilter = `(resource_key = '` + kptfile.KptFileName + `' OR resource_key LIKE '%/` + kptfile.KptFileName + `')`

// readBatchKptfilesSQL is a constant so the query text never depends on runtime input; the batch
// is passed as $1 (namespaces) and $2 (names).
const readBatchKptfilesSQL = `
		SELECT r.k8s_name_space, r.k8s_name, r.resource_key, COALESCE(b.value, '')
		FROM resources r
		JOIN UNNEST($1::text[], $2::text[]) AS batch(ns, name)
		  ON r.k8s_name_space = batch.ns AND r.k8s_name = batch.name
		LEFT JOIN ` + resourceBlobJoinOn + `
		WHERE ` + kptfileResourceFilter

// runDependentsRepair starts the repair pass run when the index version is current. Tests replace it.
var runDependentsRepair = func(ctx context.Context) { go repairDependents(ctx) }

// backfillDependents rebuilds the index before serving when it was built by another extractor
// version, or never. Otherwise it starts a background repair, for revisions written without index
// rows by an older replica during a rolling upgrade.
func backfillDependents(ctx context.Context) error {
	_, span := tracer.Start(ctx, "dbcache::backfillDependents")
	defer span.End()

	built, err := readDependentsState(ctx)
	if err != nil {
		return fmt.Errorf("backfillDependents: reading state: %w", err)
	}
	if built == dependentsExtractorVersion {
		runDependentsRepair(ctx)
		return nil
	}
	klog.Infof("backfillDependents: building the dependents index (was %q, now %q)", built, dependentsExtractorVersion)

	if err := rebuildDependents(ctx, "backfillDependents"); err != nil {
		return err
	}
	if err := writeDependentsState(ctx, dependentsExtractorVersion); err != nil {
		return fmt.Errorf("backfillDependents: recording state: %w", err)
	}
	return nil
}

// repairDependents rebuilds the index while serving. A failure is logged; the next start retries.
func repairDependents(ctx context.Context) {
	if err := rebuildDependents(ctx, "repairDependents"); err != nil {
		klog.Warningf("repairDependents: %v", err)
	}
}

// rebuildDependents re-derives the index rows of every revision from its stored Kptfiles, then
// prunes orphaned rows. It is safe alongside writers (dependents.Lock) and restartable.
func rebuildDependents(ctx context.Context, caller string) error {
	start := time.Now()
	var revisions, unnamed, unreadable, rewritten int
	var afterNS, afterName string
	for {
		batch, err := listRevisions(ctx, afterNS, afterName, dependentsBackfillBatchSize)
		if err != nil {
			return fmt.Errorf("%s: listing revisions after %s/%s: %w", caller, afterNS, afterName, err)
		}
		if len(batch) == 0 {
			break
		}

		stats, err := indexRevisionBatch(ctx, caller, batch)
		if err != nil {
			return fmt.Errorf("%s: indexing a batch after %s/%s: %w", caller, afterNS, afterName, err)
		}
		revisions += len(batch)
		unnamed += stats.unnamed
		unreadable += stats.unreadable
		rewritten += stats.rewritten

		last := batch[len(batch)-1]
		afterNS, afterName = last.Namespace, last.Name
		if len(batch) < dependentsBackfillBatchSize {
			break
		}
	}

	pruned, err := dependents.PruneOrphans(ctx, dbtxAdapter{db: GetDB().db}, dependents.LegacyLiveness())
	if err != nil {
		return fmt.Errorf("%s: %w", caller, err)
	}

	// Info only when the pass changed something or found a problem; a clean repair is routine.
	logger := klog.V(3)
	if caller == "backfillDependents" || rewritten > 0 || pruned > 0 || unreadable > 0 {
		logger = klog.V(0)
	}
	logger.Infof("%s: %d revisions in %v: %d rewritten, %d orphaned rows removed, %d unreadable Kptfiles, %d upstreams without ref.name",
		caller, revisions, time.Since(start).Round(time.Millisecond), rewritten, pruned, unreadable, unnamed)
	return nil
}

// listRevisions pages non-main revisions in key order. Those without a Kptfile are included so a
// rebuild clears their rows.
func listRevisions(ctx context.Context, afterNS, afterName string, limit int) ([]dependents.Key, error) {
	rows, err := GetDB().db.Query(ctx, `
		SELECT k8s_name_space, k8s_name FROM package_revisions
		WHERE revision != -1 AND (k8s_name_space, k8s_name) > ($1, $2)
		ORDER BY k8s_name_space, k8s_name
		LIMIT $3`, afterNS, afterName, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var batch []dependents.Key
	for rows.Next() {
		var k dependents.Key
		if err := rows.Scan(&k.Namespace, &k.Name); err != nil {
			return nil, err
		}
		batch = append(batch, k)
	}
	return batch, rows.Err()
}

type batchStats struct{ unnamed, unreadable, rewritten int }

// indexRevisionBatch locks the batch, reads its Kptfiles and stored rows, and rewrites only the
// revisions whose rows changed, in one transaction.
func indexRevisionBatch(ctx context.Context, caller string, batch []dependents.Key) (batchStats, error) {
	var stats batchStats

	tx, err := GetDB().db.BeginTx(ctx, nil)
	if err != nil {
		return stats, err
	}
	defer tx.Rollback() //nolint:errcheck

	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1)`, dependentsBackfillLock); err != nil {
		return stats, err
	}
	if err := dependents.LockAll(ctx, tx, batch); err != nil {
		return stats, err
	}

	kptfiles, err := readBatchKptfiles(ctx, tx, batch)
	if err != nil {
		return stats, err
	}
	stored, err := dependents.Rows(ctx, tx, dependents.SourceV1Alpha1, batch)
	if err != nil {
		return stats, err
	}

	changed := map[dependents.Key][]dependents.Upstream{}
	for _, k := range batch {
		result, scanErr := dependents.Scan(kptfiles[k])
		if scanErr != nil {
			klog.V(3).Infof("%s: unreadable Kptfiles in %s/%s keep their previous index rows: %v", caller, k.Namespace, k.Name, scanErr)
		}
		desired := dependents.Desired(stored[k], result)
		if !slices.Equal(desired, stored[k]) {
			changed[k] = desired
		}
		stats.unnamed += result.UnnamedUpstreams
		stats.unreadable += len(result.Unreadable)
	}
	if err := dependents.ReplaceAll(ctx, tx, dependents.SourceV1Alpha1, changed); err != nil {
		return stats, err
	}
	stats.rewritten = len(changed)

	return stats, tx.Commit()
}

// readBatchKptfiles returns the Kptfiles of each revision in batch.
func readBatchKptfiles(ctx context.Context, tx *sql.Tx, batch []dependents.Key) (map[dependents.Key]map[string]string, error) {
	namespaces := make([]string, len(batch))
	names := make([]string, len(batch))
	for i, k := range batch {
		namespaces[i], names[i] = k.Namespace, k.Name
	}

	rows, err := tx.QueryContext(ctx, readBatchKptfilesSQL, namespaces, names)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	kptfiles := make(map[dependents.Key]map[string]string, len(batch))
	for rows.Next() {
		var k dependents.Key
		var resourceKey, content string
		if err := rows.Scan(&k.Namespace, &k.Name, &resourceKey, &content); err != nil {
			return nil, err
		}
		if kptfiles[k] == nil {
			kptfiles[k] = map[string]string{}
		}
		kptfiles[k][resourceKey] = content
	}
	return kptfiles, rows.Err()
}

func readDependentsState(ctx context.Context) (string, error) {
	row := GetDB().db.QueryRow(ctx, `SELECT value FROM package_dependents_state WHERE key=$1`, dependentsStateKey)
	if row == nil {
		return "", fmt.Errorf("the database is not open")
	}
	var value string
	if err := row.Scan(&value); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		return "", err
	}
	return value, nil
}

func writeDependentsState(ctx context.Context, value string) error {
	_, err := GetDB().db.Exec(ctx, `
		INSERT INTO package_dependents_state (key, value) VALUES ($1, $2)
		ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`, dependentsStateKey, value)
	return err
}
