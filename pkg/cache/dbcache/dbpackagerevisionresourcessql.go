// Copyright 2024-2026 The kpt Authors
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

	"github.com/kptdev/porch/api/porch/key"
	"github.com/kptdev/porch/internal/telemetry"
	"github.com/kptdev/porch/pkg/util/selector"
	"k8s.io/klog/v2"
)

func pkgRevResourceReadFromDB(ctx context.Context, prk key.PackageRevisionKey, resKey string) (string, string, error) {
	_, span := tracer.Start(ctx, "dbpackagerevisionresourcessql::pkgRevResourceReadFromDB")
	defer span.End()

	klog.V(5).Infof("pkgRevResourceReadFromDB: reading package revision resource %+v:%q", prk, resKey)

	sqlStatement := `SELECT resource_value FROM resources WHERE k8s_name_space=$1 AND k8s_name=$2 AND resource_key=$3`

	var resVal string

	klog.V(6).Infof("pkgRevResourceReadFromDB: running query %q on package revision %+v key %q", sqlStatement, prk, resKey)
	err := GetDB().db.QueryRow(ctx, sqlStatement, prk.K8SNS(), prk.K8SName(), resKey).Scan(&resVal)

	if err != nil {
		if err == sql.ErrNoRows {
			klog.V(5).Infof("pkgRevResourceReadFromDB: package revision resource not found in db %+v:%q", prk, resKey)
		} else {
			klog.Warningf("pkgRevResourceReadFromDB: reading package revision resource %+v:%q returned err: %q", prk, resKey, err)
		}
		return resKey, "", err
	}

	klog.V(5).Infof("pkgRevResourceReadFromDB: reading package succeeded %+v:%q", prk, resKey)

	return resKey, resVal, err
}

func pkgRevResourcesReadFromDB(ctx context.Context, prk key.PackageRevisionKey, selector selector.PRRGet) (map[string]string, error) {
	_, span := tracer.Start(ctx, "dbpackagerevisionresourcessql::pkgRevResourcesReadFromDB")
	defer span.End()

	klog.V(5).Infof("pkgRevResourcesReadFromDB: reading package revision resource %+v", prk)

	if selector.PathOnly {
		return pkgRevResourceKeysReadFromDB(ctx, prk, selector)
	}
	return pkgRevResourceContentsReadFromDB(ctx, prk, selector)
}

func pkgRevResourceKeysReadFromDB(ctx context.Context, prk key.PackageRevisionKey, sel selector.PRRGet) (map[string]string, error) {
	resources := make(map[string]string, len(sel.FilePaths))
	query, args := pkgRevResourcesQuerySQL(prk, sel)
	klog.V(6).Infof("pkgRevResourceKeysReadFromDB: running query %q on package revision %+v", query, prk)

	err := GetDB().db.ScanTextColumns(ctx, query, args, 1, func(cols []string) error {
		resources[cols[0]] = ""
		return nil
	})
	if err == nil {
		klog.V(5).Infof("pkgRevResourceKeysReadFromDB: query succeeded for %q", prk)
		return resources, nil
	}
	if !errors.Is(err, ErrPgxQueryUnsupported) {
		klog.Warningf("pkgRevResourceKeysReadFromDB: query failed for %+v: %q", prk, err)
		return nil, err
	}

	rows, err := pkgRevResourcesDbQuery(ctx, prk, sel)
	if err != nil {
		klog.Warningf("pkgRevResourceKeysReadFromDB: query failed for %+v: %q", prk, err)
		return nil, err
	}
	defer rows.Close()

	for rows.Next() {
		var resKey string
		if err := rows.Scan(&resKey); err != nil {
			return nil, err
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		resources[resKey] = ""
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	klog.V(5).Infof("pkgRevResourceKeysReadFromDB: query succeeded for %q", prk)
	return resources, nil
}

func pkgRevResourceContentsReadFromDB(ctx context.Context, prk key.PackageRevisionKey, sel selector.PRRGet) (map[string]string, error) {
	var resources map[string]string
	if sel.IsAllFiles() {
		resources = make(map[string]string)
	} else {
		resources = make(map[string]string, len(sel.FilePaths))
	}
	query, args := pkgRevResourcesQuerySQL(prk, sel)
	klog.V(6).Infof("pkgRevResourceContentsReadFromDB: running query %q on package revision %+v", query, prk)

	err := GetDB().db.ScanTextColumns(ctx, query, args, 2, func(cols []string) error {
		resources[cols[0]] = cols[1]
		return nil
	})
	if err == nil {
		klog.V(5).Infof("pkgRevResourceContentsReadFromDB: query succeeded for %q", prk)
		return resources, nil
	}
	if !errors.Is(err, ErrPgxQueryUnsupported) {
		klog.Warningf("pkgRevResourceContentsReadFromDB: query failed for %+v: %q", prk, err)
		return nil, err
	}

	rows, err := pkgRevResourcesDbQuery(ctx, prk, sel)
	if err != nil {
		klog.Warningf("pkgRevResourceContentsReadFromDB: query failed for %+v: %q", prk, err)
		return nil, err
	}
	defer rows.Close()

	for rows.Next() {
		var resKey, resVal string
		if err := rows.Scan(&resKey, &resVal); err != nil {
			return nil, err
		}
		resources[resKey] = resVal
	}

	if err := rows.Err(); err != nil {
		klog.Warningf("pkgRevResourcesReadFromDB: row iteration failed for %+v: %q", prk, err)
		return nil, err
	}

	klog.V(5).Infof("pkgRevResourceContentsReadFromDB: query succeeded for %q", prk)
	return resources, nil
}

func pkgRevResourcesQuerySQL(prk key.PackageRevisionKey, selector selector.PRRGet) (string, []any) {
	cols := "resource_key, resource_value"
	if selector.PathOnly {
		cols = "resource_key"
	}
	if selector.IsAllFiles() {
		return fmt.Sprintf(`SELECT %s FROM resources WHERE k8s_name_space=$1 AND k8s_name=$2`, cols),
			[]any{prk.K8SNS(), prk.K8SName()}
	}
	return fmt.Sprintf(`SELECT %s FROM resources WHERE k8s_name_space=$1 AND k8s_name=$2 AND resource_key=ANY($3)`, cols),
		[]any{prk.K8SNS(), prk.K8SName(), selector.FilePaths}
}

func pkgRevResourcesDbQuery(ctx context.Context, prk key.PackageRevisionKey, selector selector.PRRGet) (*sql.Rows, error) {
	sqlStatement, args := pkgRevResourcesQuerySQL(prk, selector)
	if selector.IsAllFiles() {
		klog.V(6).Infof("pkgRevResourcesReadFromDB: running query %q on package revision %+v", sqlStatement, prk)
	} else {
		klog.V(6).Infof("pkgRevResourcesReadFromDB: running query %q on package revision %+v filter the files %q", sqlStatement, prk, selector.FilePaths)
	}
	return GetDB().db.Query(ctx, sqlStatement, args...)
}

func pkgRevResourceWriteToDB(ctx context.Context, prk key.PackageRevisionKey, resKey, resVal string) error {
	_, span := tracer.Start(ctx, "dbpackagerevisionresourcessql::pkgRevResourceWriteToDB")
	defer span.End()

	klog.V(5).Infof("pkgRevResourceWriteToDB: writing package revision resource %+v=%q for %q", resKey, resVal, prk)

	sqlStatement := `
		INSERT INTO resources (k8s_name_space, k8s_name, revision, resource_key, resource_value)
			VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (k8s_name_space, k8s_name, resource_key)
			DO UPDATE SET resource_value = EXCLUDED.resource_value`

	klog.V(6).Infof("pkgRevResourceWriteToDB: running query %q on package revision %+v", sqlStatement, prk)
	if _, err := GetDB().db.Exec(ctx, sqlStatement, prk.K8SNS(), prk.K8SName(), prk.Revision, resKey, resVal); err != nil {
		klog.Warningf("pkgRevResourceWriteToDB: query failed on package revision %+v: %q", prk, err)
		return err
	}
	klog.V(5).Infof("pkgRevResourceWriteToDB: query succeeded, row created/updated")
	return nil
}

func pkgRevResourcesWriteToDB(ctx context.Context, pr *dbPackageRevision) error {
	_, span := tracer.Start(ctx, "dbpackagerevisionresourcessql::pkgRevResourcesWriteToDB")
	defer span.End()

	prk := pr.Key()

	tx, err := GetDB().db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("pkgRevResourcesWriteToDB: begin tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	// Delete all existing resources within the transaction.
	if _, err := tx.ExecContext(ctx, `DELETE FROM resources WHERE k8s_name_space=$1 AND k8s_name=$2`, prk.K8SNS(), prk.K8SName()); err != nil {
		klog.Warningf("pkgRevResourcesWriteToDB: delete failed for %+v: %q", prk, err)
		return err
	}

	// Same transaction as the content, so the index never disagrees with it.
	if err := indexDependents(ctx, tx, prk, pr.resources); err != nil {
		klog.Warningf("pkgRevResourcesWriteToDB: %q", err)
		return err
	}

	if len(pr.resources) == 0 {
		klog.Warningf("pkgRevResourcesWriteToDB: pr %+v has no resources", prk)
		return tx.Commit()
	}

	klog.V(5).Infof("pkgRevResourcesWriteToDB: writing %d resources for %+v", len(pr.resources), prk)

	if err := pkgRevResourcesChunkedInsert(ctx, tx, prk, pr.resources); err != nil {
		klog.Warningf("pkgRevResourcesWriteToDB: chunked insert failed for %+v: %q", prk, err)
		return err
	}

	klog.V(5).Infof("pkgRevResourcesWriteToDB: query succeeded, row created/updated")
	return tx.Commit()
}

const (
	resourceInsertMaxRows       = 1000
	resourceInsertMaxValueBytes = 4 * 1024 * 1024
	resourceInsertSQL           = `INSERT INTO resources (k8s_name_space, k8s_name, revision, resource_key, resource_value)
SELECT * FROM UNNEST($1::text[], $2::text[], $3::integer[], $4::text[], $5::text[])`
)

func pkgRevResourcesChunkedInsert(ctx context.Context, tx *sql.Tx, prk key.PackageRevisionKey, resources map[string]string) error {
	ns := prk.K8SNS()
	name := prk.K8SName()
	rev := prk.Revision

	chunkCap := resourceInsertMaxRows
	if n := len(resources); n > 0 && n < chunkCap {
		chunkCap = n
	}
	namespaces := make([]string, 0, chunkCap)
	names := make([]string, 0, chunkCap)
	revs := make([]int, 0, chunkCap)
	keys := make([]string, 0, chunkCap)
	vals := make([]string, 0, chunkCap)
	chunkValueBytes := 0

	flush := func() error {
		if len(keys) == 0 {
			return nil
		}
		if _, err := tx.ExecContext(ctx, resourceInsertSQL, namespaces, names, revs, keys, vals); err != nil {
			return err
		}
		namespaces = namespaces[:0]
		names = names[:0]
		revs = revs[:0]
		keys = keys[:0]
		vals = vals[:0]
		chunkValueBytes = 0
		return nil
	}

	for resKey, resVal := range resources {
		if len(keys) > 0 && (len(keys) >= resourceInsertMaxRows || chunkValueBytes+len(resVal) > resourceInsertMaxValueBytes) {
			if err := flush(); err != nil {
				return err
			}
		}
		namespaces = append(namespaces, ns)
		names = append(names, name)
		revs = append(revs, rev)
		keys = append(keys, resKey)
		vals = append(vals, resVal)
		chunkValueBytes += len(resVal)
	}

	return flush()
}

func pkgRevResourcesDeleteFromDB(ctx context.Context, prk key.PackageRevisionKey) error {
	_, span := tracer.Start(ctx, "dbpackagerevisionresourcessql::pkgRevResourcesDeleteFromDB")
	defer span.End()

	klog.V(5).Infof("pkgRevResourcesDeleteFromDB: deleting package revision %+v", prk)

	sqlStatement := `DELETE FROM resources WHERE k8s_name_space=$1 AND k8s_name=$2`

	klog.V(6).Infof("pkgRevResourcesDeleteFromDB: running query %q on package revision %+v", sqlStatement, prk)
	_, err := GetDB().db.Exec(ctx, sqlStatement, prk.K8SNS(), prk.K8SName())

	if err == nil {
		klog.V(5).Infof("pkgRevResourcesDeleteFromDB: deleted package revision resources for %+v", prk)
		telemetry.RecordPackageRevisionResourcesSize(ctx, prk, 0)
	} else {
		klog.Warningf("pkgRevResourcesDeleteFromDB: deletion of package revision resources for %+v failed: %q", prk, err)
	}
	return err
}
