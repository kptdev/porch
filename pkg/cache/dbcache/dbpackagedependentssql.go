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
// write's transaction, so the index never disagrees with the content.
func indexDependents(ctx context.Context, tx dependents.DBTX, prk key.PackageRevisionKey, resources map[string]string) error {
	if err := dependents.Lock(ctx, tx, prk.K8SNS(), prk.K8SName()); err != nil {
		return fmt.Errorf("indexing dependents of %+v: %w", prk, err)
	}

	var upstreams []dependents.Upstream
	if prk.Revision != mainRevision {
		var decodeErr error
		upstreams, decodeErr = dependents.FromResources(resources)
		if decodeErr != nil {
			klog.Warningf("indexDependents: some Kptfiles of %+v could not be read, their upstreams are not indexed: %v", prk, decodeErr)
		}
	}

	if err := dependents.Replace(ctx, tx, dependents.SourceV1Alpha1, prk.K8SNS(), prk.K8SName(), upstreams); err != nil {
		return fmt.Errorf("indexing dependents of %+v: %w", prk, err)
	}
	return nil
}

// dependentsDeleteFromDB removes the index rows of a package revision.
func dependentsDeleteFromDB(ctx context.Context, prk key.PackageRevisionKey) error {
	if err := dependents.Delete(ctx, dbtxAdapter{db: GetDB().db},
		dependents.SourceV1Alpha1, prk.K8SNS(), prk.K8SName()); err != nil {
		return fmt.Errorf("deleting dependents of %+v: %w", prk, err)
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

// backfillDependents rebuilds the index when it was built by another extractor version, or never.
// It is restartable (the version is recorded last) and safe alongside writers (dependents.Lock).
func backfillDependents(ctx context.Context) error {
	_, span := tracer.Start(ctx, "dbcache::backfillDependents")
	defer span.End()

	built, err := readDependentsState(ctx)
	if err != nil {
		return fmt.Errorf("backfillDependents: reading state: %w", err)
	}
	if built == dependentsExtractorVersion {
		return nil
	}
	klog.Infof("backfillDependents: building the dependents index (was %q, now %q)", built, dependentsExtractorVersion)

	var revisions, edges, unnamed int
	var afterNS, afterName string
	for {
		batch, err := listRevisions(ctx, afterNS, afterName, dependentsBackfillBatchSize)
		if err != nil {
			return fmt.Errorf("backfillDependents: listing revisions after %s/%s: %w", afterNS, afterName, err)
		}
		if len(batch) == 0 {
			break
		}

		stats, err := indexRevisionBatch(ctx, batch)
		if err != nil {
			return fmt.Errorf("backfillDependents: indexing a batch after %s/%s: %w", afterNS, afterName, err)
		}
		revisions += len(batch)
		edges += stats.edges
		unnamed += stats.unnamed

		last := batch[len(batch)-1]
		afterNS, afterName = last.ns, last.name
		if len(batch) < dependentsBackfillBatchSize {
			break
		}
	}

	pruned, err := dependents.PruneOrphans(ctx, dbtxAdapter{db: GetDB().db}, dependents.LegacyLiveness())
	if err != nil {
		return fmt.Errorf("backfillDependents: %w", err)
	}

	if err := writeDependentsState(ctx, dependentsExtractorVersion); err != nil {
		return fmt.Errorf("backfillDependents: recording state: %w", err)
	}

	klog.Infof("backfillDependents: indexed %d upstream references in %d package revisions, removed %d orphaned rows; "+
		"%d Kptfiles name an upstream without upstream.ref.name and are not indexed", edges, revisions, pruned, unnamed)
	return nil
}

type revisionRef struct{ ns, name string }

// listRevisions pages non-main revisions in key order. Those without a Kptfile are included so a
// rebuild clears their rows.
func listRevisions(ctx context.Context, afterNS, afterName string, limit int) ([]revisionRef, error) {
	rows, err := GetDB().db.Query(ctx, `
		SELECT k8s_name_space, k8s_name FROM package_revisions
		WHERE revision != -1 AND (k8s_name_space, k8s_name) > ($1, $2)
		ORDER BY k8s_name_space, k8s_name
		LIMIT $3`, afterNS, afterName, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var batch []revisionRef
	for rows.Next() {
		var r revisionRef
		if err := rows.Scan(&r.ns, &r.name); err != nil {
			return nil, err
		}
		batch = append(batch, r)
	}
	return batch, rows.Err()
}

type batchStats struct{ edges, unnamed int }

// indexRevisionBatch locks the batch, then reads its Kptfiles and replaces its rows, in one
// transaction. Locks are taken in key order.
func indexRevisionBatch(ctx context.Context, batch []revisionRef) (batchStats, error) {
	var stats batchStats

	namespaces := make([]string, len(batch))
	names := make([]string, len(batch))
	for i, r := range batch {
		namespaces[i], names[i] = r.ns, r.name
	}

	tx, err := GetDB().db.BeginTx(ctx, nil)
	if err != nil {
		return stats, err
	}
	defer tx.Rollback() //nolint:errcheck

	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1)`, dependentsBackfillLock); err != nil {
		return stats, err
	}
	for _, r := range batch {
		if err := dependents.Lock(ctx, tx, r.ns, r.name); err != nil {
			return stats, err
		}
	}

	rows, err := tx.QueryContext(ctx, `
		SELECT r.k8s_name_space, r.k8s_name, r.resource_key, r.resource_value
		FROM resources r
		JOIN UNNEST($1::text[], $2::text[]) AS b(ns, name)
		  ON r.k8s_name_space = b.ns AND r.k8s_name = b.name
		WHERE `+kptfileResourceFilter, namespaces, names)
	if err != nil {
		return stats, err
	}
	kptfiles := make(map[revisionRef]map[string]string, len(batch))
	for rows.Next() {
		var r revisionRef
		var resourceKey, content string
		if err := rows.Scan(&r.ns, &r.name, &resourceKey, &content); err != nil {
			rows.Close()
			return stats, err
		}
		if kptfiles[r] == nil {
			kptfiles[r] = map[string]string{}
		}
		kptfiles[r][resourceKey] = content
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return stats, err
	}

	for _, r := range batch {
		result, scanErr := dependents.Scan(kptfiles[r])
		if scanErr != nil {
			klog.Warningf("backfillDependents: some Kptfiles of %s/%s could not be read, their upstreams are not indexed: %v", r.ns, r.name, scanErr)
		}
		if err := dependents.Replace(ctx, tx, dependents.SourceV1Alpha1, r.ns, r.name, result.Upstreams); err != nil {
			return stats, err
		}
		stats.edges += len(result.Upstreams)
		stats.unnamed += result.UnnamedUpstreams
	}

	return stats, tx.Commit()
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
