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
	"regexp"
	"strings"
	"time"

	kptfile "github.com/kptdev/kpt/api/kptfile/v1"
	"github.com/kptdev/kpt/pkg/kptfile/kptfileutil"
	"github.com/kptdev/porch/api/porch/key"
	porchapi "github.com/kptdev/porch/api/porch/v1alpha1"
	cachetypes "github.com/kptdev/porch/pkg/cache/types"
	"github.com/kptdev/porch/pkg/repository"
	"github.com/kptdev/porch/pkg/util/selector"
	"k8s.io/klog/v2"
)

func pkgRevReadFromDB(ctx context.Context, prk key.PackageRevisionKey, readResources bool, selector selector.PRRGet) (*dbPackageRevision, error) {
	_, span := tracer.Start(ctx, "dbpackagerevisionsql::pkgRevReadFromDB")
	defer span.End()

	klog.V(5).Infof("pkgRevReadFromDB: reading package revision %+v", prk)

	sqlStatement := `
		SELECT
			repositories.k8s_name_space,
			repositories.k8s_name,
			repositories.directory,
			repositories.default_ws_name,
			repositories.deployment,
			packages.k8s_name,
			packages.package_path,
			package_revisions.k8s_name,
			package_revisions.revision,
			package_revisions.meta,
			package_revisions.spec,
			package_revisions.updated,
			package_revisions.updatedby,
			package_revisions.lifecycle,
			package_revisions.ext_pr_id,
			package_revisions.latest,
			package_revisions.tasks,
			package_revisions.kptfile_status,
			package_revisions.resources_size,
			package_revisions.last_pushed_db_updated
		FROM package_revisions INNER JOIN packages
			ON package_revisions.k8s_name_space=packages.k8s_name_space AND package_revisions.package_k8s_name=packages.k8s_name
		 INNER JOIN repositories
			ON packages.k8s_name_space=repositories.k8s_name_space AND packages.repo_k8s_name=repositories.k8s_name
		WHERE package_revisions.k8s_name_space=$1 AND package_revisions.k8s_name=$2
		ORDER BY package_revisions.k8s_name_space, package_revisions.k8s_name
	`

	klog.V(6).Infof("pkgRevReadFromDB: running query %q on package revision %+v", sqlStatement, prk)
	rows, err := GetDB().db.Query(ctx, sqlStatement, prk.K8SNS(), prk.K8SName())
	if err != nil {
		klog.Warningf("pkgRevReadFromDB: reading package revision %+v returned err: %q", prk, err)
		return nil, err
	}

	prs, err := pkgRevScanRowsFromDB(ctx, rows)
	if err != nil {
		klog.Warningf("pkgRevReadFromDB: reading package revision %+v returned err: %q", prk, err)
		return nil, err
	}

	if len(prs) == 0 {
		return nil, sql.ErrNoRows
	}

	if len(prs) > 1 {
		err := fmt.Errorf("pkgRevReadFromDB: reading package revision %+v should return 1 package revision, it returned %d package revisions", prk, len(prs))
		klog.Warning(err)
		return nil, err
	}

	readPr := prs[0]

	if !readResources {
		return readPr, nil
	}

	resources, err := pkgRevResourcesReadFromDB(ctx, readPr.Key(), selector)
	if err != nil {
		return nil, err
	}

	readPr.resources = resources
	return readPr, err
}

func pkgRevListPRsFromDB(ctx context.Context, filter repository.ListPackageRevisionFilter) ([]*dbPackageRevision, error) {
	_, span := tracer.Start(ctx, "dbrepositorysql::pkgRevListPRsFromDB")
	defer span.End()

	klog.V(5).Infof("pkgRevListPRsFromDB: listing package revisions for filter %+v", filter)

	sqlStatement := `
		SELECT
			repositories.k8s_name_space,
			repositories.k8s_name,
			repositories.directory,
			repositories.default_ws_name,
			repositories.deployment,
			packages.k8s_name,
			packages.package_path,
			package_revisions.k8s_name,
			package_revisions.revision,
			package_revisions.meta,
			package_revisions.spec,
			package_revisions.updated,
			package_revisions.updatedby,
			package_revisions.lifecycle,
			package_revisions.ext_pr_id,
			package_revisions.latest,
			package_revisions.tasks,
			package_revisions.kptfile_status,
			package_revisions.resources_size,
			package_revisions.last_pushed_db_updated
		FROM package_revisions
		INNER JOIN packages
			ON package_revisions.k8s_name_space=packages.k8s_name_space AND package_revisions.package_k8s_name=packages.k8s_name
		INNER JOIN repositories
			ON packages.k8s_name_space=repositories.k8s_name_space AND packages.repo_k8s_name=repositories.k8s_name
	`

	sqlStatement += prListFilter2WhereClause(filter)

	sqlStatement += `
			ORDER BY package_revisions.k8s_name_space, package_revisions.k8s_name
	`

	klog.V(6).Infof("pkgRevListPRsFromDB: running query %q on package revisions with filter %+v", sqlStatement, filter)
	rows, err := GetDB().db.Query(ctx, sqlStatement)
	if err != nil {
		klog.Warningf("pkgRevListPRsFromDB: reading package revision list for filter %+v returned err: %q", filter, err)
		return nil, err
	}

	return pkgRevScanRowsFromDB(ctx, rows)
}

func pkgRevReadPRsFromDB(ctx context.Context, pk key.PackageKey) ([]*dbPackageRevision, error) {
	_, span := tracer.Start(ctx, "dbpackagerevisionsql::pkgRevReadPRsFromDB")
	defer span.End()

	klog.V(5).Infof("pkgRevReadPRsFromDB: reading package revisions for package %+v", pk)

	sqlStatement := `
		SELECT
			repositories.k8s_name_space,
			repositories.k8s_name,
			repositories.directory,
			repositories.default_ws_name,
			repositories.deployment,
			packages.k8s_name,
			packages.package_path,
			package_revisions.k8s_name,
			package_revisions.revision,
			package_revisions.meta,
			package_revisions.spec,
			package_revisions.updated,
			package_revisions.updatedby,
			package_revisions.lifecycle,
			package_revisions.ext_pr_id,
			package_revisions.latest,
			package_revisions.tasks,
			package_revisions.kptfile_status,
			package_revisions.resources_size,
			package_revisions.last_pushed_db_updated
		FROM package_revisions INNER JOIN packages
			ON package_revisions.k8s_name_space=packages.k8s_name_space AND package_revisions.package_k8s_name=packages.k8s_name
		 INNER JOIN repositories
			ON packages.k8s_name_space=repositories.k8s_name_space AND packages.repo_k8s_name=repositories.k8s_name
		WHERE packages.k8s_name_space=$1 AND packages.k8s_name=$2
		ORDER BY package_revisions.k8s_name_space, package_revisions.k8s_name
	`

	return pkgRevReadPRListFromDB(ctx, pk, sqlStatement)
}

func pkgRevGetlatestRevFromDB(ctx context.Context, pk key.PackageKey) (int, error) {
	latestPR, err := pkgRevReadLatestPRFromDB(ctx, pk)
	if err != nil {
		return 0, err
	}

	if latestPR != nil {
		return latestPR.Key().Revision, nil
	} else {
		return 0, nil
	}
}

func pkgRevReadLatestPRFromDB(ctx context.Context, pk key.PackageKey) (*dbPackageRevision, error) {
	_, span := tracer.Start(ctx, "dbpackagerevisionsql::pkgRevReadLatestPRFromDB")
	defer span.End()

	klog.V(5).Infof("pkgRevReadLatestPRFromDB: reading latest package revision for package %+v", pk)

	sqlStatement := `
		SELECT
			repositories.k8s_name_space,
			repositories.k8s_name,
			repositories.directory,
			repositories.default_ws_name,
			repositories.deployment,
			packages.k8s_name,
			packages.package_path,
			package_revisions.k8s_name,
			package_revisions.revision,
			package_revisions.meta,
			package_revisions.spec,
			package_revisions.updated,
			package_revisions.updatedby,
			package_revisions.lifecycle,
			package_revisions.ext_pr_id,
			package_revisions.latest,
			package_revisions.tasks,
			package_revisions.kptfile_status,
			package_revisions.resources_size,
			package_revisions.last_pushed_db_updated
		FROM package_revisions INNER JOIN packages
			ON package_revisions.k8s_name_space=packages.k8s_name_space AND package_revisions.package_k8s_name=packages.k8s_name
		 INNER JOIN repositories
			ON packages.k8s_name_space=repositories.k8s_name_space AND packages.repo_k8s_name=repositories.k8s_name
		WHERE packages.k8s_name_space=$1 AND packages.k8s_name=$2 AND package_revisions.latest=TRUE
			AND package_revisions.revision > 0
		ORDER BY package_revisions.k8s_name_space, package_revisions.k8s_name
	`

	// Exclude the main-branch placeholder (revision -1): the "latest revision" used
	// to derive the next published revision number must only consider numbered
	// revisions. Otherwise publishPR computes latestRev(-1)+1 = 0 and persists a
	// Published revision with revision 0, which the DB trigger rejects (P0001).
	latestPRList, err := pkgRevReadPRListFromDB(ctx, pk, sqlStatement)
	if err != nil {
		return nil, err
	}

	switch len(latestPRList) {
	case 1:
		return latestPRList[0], nil
	case 0:
		return nil, nil
	default:
		err := fmt.Errorf("multiple latest package revisions with revision %d for package %+v found in DB", latestPRList[0].pkgRevKey.Revision, pk)
		klog.Warning(err)
		return nil, err
	}
}

func pkgRevReadPRListFromDB(ctx context.Context, pk key.PackageKey, sqlStatement string) ([]*dbPackageRevision, error) {
	_, span := tracer.Start(ctx, "dbpackagerevisionsql::pkgRevReadPRsFromDB")
	defer span.End()

	klog.V(5).Infof("pkgRevReadPRListFromDB: reading package revisions for package %+v", pk)

	klog.V(6).Infof("pkgRevReadPRListFromDB: running query %q on package revisions for package %+v", sqlStatement, pk)
	rows, err := GetDB().db.Query(ctx, sqlStatement, pk.K8SNS(), pk.K8SName())
	if err != nil {
		klog.Warningf("pkgRevReadPRListFromDB: query failed for %+v: %q", pk, err)
		return nil, err
	}

	klog.V(5).Infof("pkgRevReadPRListFromDB: query succeeded for %+v", pk)

	prs, err := pkgRevScanRowsFromDB(ctx, rows)

	if err != nil {
		if err == sql.ErrNoRows {
			klog.V(5).Infof("pkgRevReadPRListFromDB: package revisions for package %+v not found in db", pk)
		} else {
			klog.Warningf("pkgRevReadPRListFromDB: reading package revisions for package %+v returned err: %q", pk, err)
		}
		return nil, err
	}

	return prs, nil
}

func pkgRevScanRowsFromDB(ctx context.Context, rows *sql.Rows) ([]*dbPackageRevision, error) {
	_, span := tracer.Start(ctx, "dbpackagesql::pkgScanRowsFromDB")
	defer span.End()

	defer rows.Close()

	klog.V(5).Info("pkgRevScanRowsFromDB: scanning rows returned from query")

	var dbPkgRevs []*dbPackageRevision

	for rows.Next() {
		var pkgRev dbPackageRevision
		var pkgK8SName, prK8SName, metaAsJSON, specAsJSON, extPRID, tasks, kptfileStatusJSON string
		var lastPushedDbUpdated sql.NullTime

		err := rows.Scan(
			&pkgRev.pkgRevKey.PkgKey.RepoKey.Namespace,
			&pkgRev.pkgRevKey.PkgKey.RepoKey.Name,
			&pkgRev.pkgRevKey.PkgKey.RepoKey.Path,
			&pkgRev.pkgRevKey.PkgKey.RepoKey.PlaceholderWSname,
			&pkgRev.deployment,
			&pkgK8SName,
			&pkgRev.pkgRevKey.PkgKey.Path,
			&prK8SName,
			&pkgRev.pkgRevKey.Revision,
			&metaAsJSON,
			&specAsJSON,
			&pkgRev.updated,
			&pkgRev.updatedBy,
			&pkgRev.lifecycle,
			&extPRID,
			&pkgRev.latest,
			&tasks,
			&kptfileStatusJSON,
			&pkgRev.resourcesSizeBytes,
			&lastPushedDbUpdated)

		if err != nil {
			klog.Warningf("pkgRevScanRowsFromDB: scanning rows failed: %q", err)
			return nil, err
		}

		if lastPushedDbUpdated.Valid {
			dbUpdated := lastPushedDbUpdated.Time
			pkgRev.lastPushedDbUpdated = &dbUpdated
		}

		repo := cachetypes.CacheInstance.GetRepository(pkgRev.pkgRevKey.PkgKey.RepoKey)
		if repo != nil {
			if dbRepo, ok := repo.(*dbRepository); ok {
				pkgRev.repo = dbRepo
			} else {
				klog.Warningf("pkgRevScanRowsFromDB: repository %+v is not a dbRepository for package revision %s", pkgRev.pkgRevKey.PkgKey.RepoKey, prK8SName)
			}
		}
		pkgRev.pkgRevKey.PkgKey.Package = key.K8SName2PkgName(pkgK8SName)
		pkgRev.pkgRevKey.WorkspaceName = key.K8SName2PkgRevWSName(pkgK8SName, prK8SName)
		setValueFromJSON(metaAsJSON, &pkgRev.meta)
		setValueFromJSON(specAsJSON, &pkgRev.spec)
		setValueFromJSON(extPRID, &pkgRev.extPRID)
		setValueFromJSON(tasks, &pkgRev.tasks)
		setValueFromJSON(kptfileStatusJSON, &pkgRev.kptfileStatus)

		dbPkgRevs = append(dbPkgRevs, &pkgRev)
	}

	return dbPkgRevs, nil
}

func pkgRevWriteToDB(ctx context.Context, pr *dbPackageRevision) error {
	_, span := tracer.Start(ctx, "dbpackagerevisionsql::pkgRevWriteToDB")
	defer span.End()

	klog.V(5).Infof("pkgRevWriteToDB: writing package revision %+v", pr.Key())

	sqlStatement := `
        INSERT INTO package_revisions (k8s_name_space, k8s_name, package_k8s_name, revision, meta, spec, updated, updatedby, lifecycle, ext_pr_id, tasks, kptfile_status, resources_size, upstream_ref_name, last_pushed_db_updated)
        VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)
	`

	klog.V(6).Infof("pkgRevWriteToDB: running query %q on package revision %+v", sqlStatement, pr)

	lastPushedDbUpdated := lastPushedDbUpdatedAsNullTime(pr)

	prk := pr.Key()
	if _, err := GetDB().db.Exec(ctx,
		sqlStatement,
		prk.K8SNS(), prk.K8SName(),
		prk.PKey().K8SName(), prk.Revision, valueAsJSON(pr.meta), valueAsJSON(pr.spec), pr.updated, pr.updatedBy, pr.lifecycle, valueAsJSON(pr.extPRID), valueAsJSON(pr.tasks), valueAsJSON(pr.kptfileStatus), pr.resourcesSizeBytes, extractUpstreamRefName(pr.tasks), lastPushedDbUpdated); err == nil {
		klog.V(5).Infof("pkgRevWriteToDB: query succeeded, row created")
	} else {
		klog.Warningf("pkgRevWriteToDB: query failed for %+v %q", pr.Key(), err)
		return err
	}

	if err := pkgRevResourcesWriteToDB(ctx, pr); err == nil {
		klog.V(5).Infof("pkgRevWriteToDB: resources written to DB")
		return nil
	} else {
		klog.Warningf("pkgRevWriteToDB: resource write to DB failed: %q", err)
		return err
	}
}

func pkgRevUpdateDB(ctx context.Context, pr *dbPackageRevision, updateResources bool) error {
	_, span := tracer.Start(ctx, "dbpackagerevisionsql::pkgRevUpdateDB")
	defer span.End()

	klog.V(5).Infof("pkgRevUpdateDB: updating package revision %+v", pr.Key())

	sqlStatement := `
        UPDATE package_revisions SET package_k8s_name=$3, revision=$4, meta=$5, spec=$6, updated=$7, updatedby=$8, lifecycle=$9, ext_pr_id=$10, tasks=$11, kptfile_status=$12, resources_size=$13, upstream_ref_name=$14, last_pushed_db_updated=$15
        WHERE k8s_name_space=$1 AND k8s_name=$2
	`
	if pr.pkgRevKey.Revision == -1 {
		sqlStatement = `
    INSERT INTO package_revisions (
        k8s_name_space, k8s_name, package_k8s_name, revision, meta, spec, updated, updatedby, lifecycle, ext_pr_id, tasks, kptfile_status, resources_size, upstream_ref_name, last_pushed_db_updated
    ) VALUES (
        $1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15
    )
    ON CONFLICT (k8s_name_space, k8s_name)
    DO UPDATE SET
        package_k8s_name   = EXCLUDED.package_k8s_name,
        meta               = EXCLUDED.meta,
        revision           = EXCLUDED.revision,
        spec               = EXCLUDED.spec,
        updated            = EXCLUDED.updated,
        updatedby          = EXCLUDED.updatedby,
        lifecycle          = EXCLUDED.lifecycle,
        ext_pr_id          = EXCLUDED.ext_pr_id,
        tasks              = EXCLUDED.tasks,
        kptfile_status     = EXCLUDED.kptfile_status,
        resources_size     = EXCLUDED.resources_size,
        upstream_ref_name  = EXCLUDED.upstream_ref_name,
        last_pushed_db_updated       = EXCLUDED.last_pushed_db_updated;
	`
	}

	// Draft/Proposed rows use updated/updatedBy as last-modification (ResourceVersion).
	// After publish those same columns are status.publishedAt/publishedBy, so they
	// must not be reset by label, finalizer, or other metadata-only writes.
	if !porchapi.LifecycleIsPublished(pr.lifecycle) {
		pr.updated = time.Now()
		pr.updatedBy = getCurrentUser()
	}

	klog.V(6).Infof("pkgRevUpdateDB: running query %q on package revision %+v", sqlStatement, pr)

	lastPushedDbUpdated := lastPushedDbUpdatedAsNullTime(pr)

	prk := pr.Key()
	result, err := GetDB().db.Exec(ctx,
		sqlStatement,
		prk.K8SNS(), prk.K8SName(),
		prk.PKey().K8SName(), prk.Revision, valueAsJSON(pr.meta), valueAsJSON(pr.spec), pr.updated, pr.updatedBy, pr.lifecycle, valueAsJSON(pr.extPRID), valueAsJSON(pr.tasks), valueAsJSON(pr.kptfileStatus), pr.resourcesSizeBytes, extractUpstreamRefName(pr.tasks), lastPushedDbUpdated)

	if err == nil {
		if rowsAffected, _ := result.RowsAffected(); rowsAffected == 1 {
			klog.V(5).Infof("pkgRevUpdateDB: query succeeded, for %+v, row updated", pr.Key())
		} else {
			err = fmt.Errorf("pkgRevUpdateDB: update failed for %+v, no rows or multiple rows found for updating", pr.Key())
		}
	}

	if err != nil {
		klog.Warningf("pkgRevUpdateDB:: query failed for %+v: %q", pr.Key(), err)
		return err
	}

	if !updateResources {
		return nil
	}

	if err := pkgRevResourcesWriteToDB(ctx, pr); err == nil {
		klog.V(5).Infof("pkgRevUpdateDB: resources written to DB for %+v", pr.Key())
		return nil
	} else {
		klog.Warningf("pkgRevUpdateDB: resources write to DB failed for %+v: %q", pr.Key(), err)
		return err
	}
}

func pkgRevDeleteFromDB(ctx context.Context, prk key.PackageRevisionKey) error {
	_, span := tracer.Start(ctx, "dbpackagerevisionsql::pkgRevDeleteFromDB")
	defer span.End()

	klog.V(5).Infof("pkgRevDeleteFromDB: deleting package revision %+v", prk)

	if err := pkgRevResourcesDeleteFromDB(ctx, prk); err == nil {
		klog.V(5).Infof("pkgRevDeleteFromDB: resources deleted from DB for %+v", prk)
	} else {
		klog.Warningf("pkgRevDeleteFromDB: resources delete from DB failed: %+v", err)
		return err
	}

	sqlStatement := `
		DELETE FROM package_revisions WHERE k8s_name_space=$1 AND k8s_name=$2
	`

	klog.V(6).Infof("pkgRevDeleteFromDB: running query %q on package revision %+v", sqlStatement, prk)
	_, err := GetDB().db.Exec(ctx, sqlStatement, prk.K8SNS(), prk.K8SName())

	if err == nil {
		klog.V(5).Infof("pkgRevDeleteFromDB: deleted package revision %+v", prk)
	} else {
		klog.Warningf("pkgRevDeleteFromDB: deletion of package revision %+v failed: %q", prk, err)
	}

	return err
}

// findUpstreamRefsFromDB returns up to limit non-main package revisions that use prName as an
// upstream: by task, then by a Kptfile scan (copies, subpackages). Git-lock-only upstreams are not found.
func findUpstreamRefsFromDB(ctx context.Context, namespace, prName string, limit int) ([]cachetypes.DownstreamReference, error) {
	_, span := tracer.Start(ctx, "dbpackagerevisionsql::findUpstreamRefsFromDB")
	defer span.End()

	if prName == "" || limit <= 0 {
		return nil, nil
	}

	refs := &downstreamRefs{limit: limit, index: map[string]int{}}
	for _, find := range []func(context.Context, string, string, *downstreamRefs) error{
		findTaskUpstreamRefs, findKptfileUpstreamRefs,
	} {
		if refs.full() {
			break
		}
		if err := find(ctx, namespace, prName, refs); errors.Is(err, cachetypes.ErrUpstreamReferencesIncomplete) {
			return refs.list, err
		} else if err != nil {
			return nil, err
		}
	}
	return refs.list, nil
}

// downstreamRefs collects distinct dependents up to limit. A whole-package match wins over a subpackage one.
type downstreamRefs struct {
	limit int
	list  []cachetypes.DownstreamReference
	index map[string]int
}

func (d *downstreamRefs) full() bool { return len(d.list) >= d.limit }

func (d *downstreamRefs) add(name, subpackage string) {
	if i, seen := d.index[name]; seen {
		if subpackage == "" {
			d.list[i].Subpackage = ""
		}
		return
	}
	if d.full() {
		return
	}
	d.index[name] = len(d.list)
	d.list = append(d.list, cachetypes.DownstreamReference{Name: name, Subpackage: subpackage})
}

// findTaskUpstreamRefs adds the revisions whose clone or upgrade task names prName.
func findTaskUpstreamRefs(ctx context.Context, namespace, prName string, refs *downstreamRefs) error {
	sqlStatement := `
		SELECT k8s_name FROM package_revisions
		WHERE k8s_name_space=$1
		  AND revision != -1
		  AND upstream_ref_name != ''
		  AND upstream_ref_name=$2
		LIMIT $3
	`
	rows, err := GetDB().db.Query(ctx, sqlStatement, namespace, prName, refs.limit)
	if err != nil {
		return fmt.Errorf("upstream reference query failed: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return fmt.Errorf("upstream reference scan failed: %w", err)
		}
		refs.add(name, "")
	}
	return rows.Err()
}

// kptfileCandidateBudget caps the candidate Kptfiles read per lookup.
var kptfileCandidateBudget = 1000

// findKptfileUpstreamRefs adds the revisions with a Kptfile whose upstream.ref.name is prName.
// If the candidate budget runs out first, it returns ErrUpstreamReferencesIncomplete, so the
// check fails closed.
func findKptfileUpstreamRefs(ctx context.Context, namespace, prName string, refs *downstreamRefs) error {
	// strpos guards the regex, which is slow. The regex keeps Kptfiles where prName appears as a
	// whole name in any YAML style; decoding then confirms the reference.
	sqlStatement := `
		SELECT k8s_name, resource_key, resource_value FROM resources
		WHERE k8s_name_space=$1
		  AND revision != -1
		  AND k8s_name != $2
		  AND (resource_key = 'Kptfile' OR resource_key LIKE '%/Kptfile')
		  AND CASE WHEN strpos(resource_value, $2) > 0 THEN resource_value ~ $3 ELSE false END
		LIMIT $4
	`
	pattern := `(^|[^a-z0-9.-])` + regexp.QuoteMeta(prName) + `([^a-z0-9.-]|$)`
	rows, err := GetDB().db.Query(ctx, sqlStatement, namespace, prName, pattern, kptfileCandidateBudget)
	if err != nil {
		return fmt.Errorf("subpackage upstream reference query failed: %w", err)
	}
	defer rows.Close()
	read := 0
	for rows.Next() && !refs.full() {
		read++
		var name, resourceKey, content string
		if err := rows.Scan(&name, &resourceKey, &content); err != nil {
			return fmt.Errorf("subpackage upstream reference scan failed: %w", err)
		}
		if kptfileNamesUpstream(content, prName) {
			refs.add(name, strings.TrimSuffix(strings.TrimSuffix(resourceKey, kptfile.KptFileName), "/"))
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if read >= kptfileCandidateBudget && !refs.full() {
		return cachetypes.ErrUpstreamReferencesIncomplete
	}
	return nil
}

// kptfileNamesUpstream reports whether a Kptfile names prName as its upstream. Fails closed on decode errors.
func kptfileNamesUpstream(content, prName string) bool {
	kf, err := kptfileutil.DecodeKptfile(strings.NewReader(content))
	if err != nil {
		return true
	}
	return kf.Upstream != nil && kf.Upstream.Ref != nil && kf.Upstream.Ref.Name == prName
}

// extractUpstreamRefName extracts the upstream package revision name from tasks.
// It looks for clone tasks with an upstreamRef or upgrade tasks with a newUpstreamRef.
func extractUpstreamRefName(tasks []porchapi.Task) string {
	for _, task := range tasks {
		switch task.Type {
		case porchapi.TaskTypeClone:
			if task.Clone != nil && task.Clone.Upstream.UpstreamRef != nil && task.Clone.Upstream.UpstreamRef.Name != "" {
				return task.Clone.Upstream.UpstreamRef.Name
			}
		case porchapi.TaskTypeUpgrade:
			if task.Upgrade != nil && task.Upgrade.NewUpstream.Name != "" {
				return task.Upgrade.NewUpstream.Name
			}
		}
	}
	return ""
}

// backfillBatchSize controls how many rows are selected and updated per
// transaction during startup backfills. Keeping batches small reduces lock
// duration and contention on large databases.
const backfillBatchSize = 500

// backfillKptfileMeta populates the kptfile_status column for any package
// revisions that still have the default empty value. It reads the Kptfile
// resource for each such row, parses it, and stores the extracted status
// (conditions, upstreamLock) and updates the spec (readinessGates, packageMetadata).
// This runs once on startup to handle rows created before the column existed.
// It processes rows in batches to avoid holding long-lived locks.
// Each successfully updated row no longer matches the WHERE clause (kptfile_status
// changes from '{}'), so the next LIMIT query naturally returns the next batch.
func backfillKptfileMeta(ctx context.Context) error {
	type row struct{ ns, name, specJSON, kfYAML string }

	sqlSelect := `
		SELECT pr.k8s_name_space, pr.k8s_name, pr.spec, b.value
		FROM package_revisions pr
		JOIN resources r ON pr.k8s_name_space = r.k8s_name_space AND pr.k8s_name = r.k8s_name
		JOIN ` + resourceBlobJoinOn + `
		WHERE pr.kptfile_status = '{}' AND r.resource_key = 'Kptfile'
		ORDER BY pr.k8s_name_space, pr.k8s_name
		LIMIT $1
	`
	sqlUpdate := `UPDATE package_revisions SET kptfile_status = $3, spec = $4 WHERE k8s_name_space = $1 AND k8s_name = $2`

	totalUpdated := 0

	for {
		// Fetch a batch outside a long-running transaction.
		rows, err := GetDB().db.Query(ctx, sqlSelect, backfillBatchSize)
		if err != nil {
			return fmt.Errorf("backfillKptfileMeta: query failed: %w", err)
		}

		var pending []row
		for rows.Next() {
			var r row
			if err := rows.Scan(&r.ns, &r.name, &r.specJSON, &r.kfYAML); err != nil {
				rows.Close()
				return fmt.Errorf("backfillKptfileMeta: scan failed: %w", err)
			}
			pending = append(pending, r)
		}
		rows.Close()

		if err := rows.Err(); err != nil {
			return fmt.Errorf("backfillKptfileMeta: row iteration failed: %w", err)
		}

		if len(pending) == 0 {
			break
		}

		// Update this batch in its own short-lived transaction.
		tx, err := GetDB().db.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("backfillKptfileMeta: begin transaction failed: %w", err)
		}

		for _, r := range pending {
			resources := map[string]string{kptfile.KptFileName: r.kfYAML}
			status, gates, pkgMeta := extractFromKptfile(resources)

			var spec porchapi.PackageRevisionSpec
			setValueFromJSON(r.specJSON, &spec)
			spec.ReadinessGates = gates
			spec.PackageMetadata = pkgMeta

			if _, err := tx.ExecContext(ctx, sqlUpdate, r.ns, r.name, valueAsJSON(status), valueAsJSON(spec)); err != nil {
				tx.Rollback() //nolint:errcheck
				return fmt.Errorf("backfillKptfileMeta: update failed for %s/%s: %w", r.ns, r.name, err)
			}
		}

		if err := tx.Commit(); err != nil {
			return fmt.Errorf("backfillKptfileMeta: commit failed: %w", err)
		}

		totalUpdated += len(pending)
		klog.V(3).Infof("backfillKptfileMeta: committed batch of %d rows (total so far: %d)", len(pending), totalUpdated)

		// If we got fewer rows than the batch size, we've exhausted candidates.
		if len(pending) < backfillBatchSize {
			break
		}
	}

	if totalUpdated > 0 {
		klog.Infof("backfillKptfileMeta: populated kptfile_status for %d package revisions", totalUpdated)
	}
	return nil
}

// backfillUpstreamRefName populates the upstream_ref_name column for any package
// revisions that still have an empty value but have tasks containing upstream references.
// It parses the tasks JSON, extracts the upstream ref name, and stores it.
// This runs once on startup to handle rows created before the column existed.
// It processes rows in batches using keyset pagination for efficient seeking on large tables.
func backfillUpstreamRefName(ctx context.Context) error {
	type update struct{ ns, name, upstreamRefName string }

	sqlSelect := `
		SELECT k8s_name_space, k8s_name, tasks
		FROM package_revisions
		WHERE upstream_ref_name = ''
		  AND revision != -1
		  AND tasks != '[]' AND tasks != 'null'
		  AND (k8s_name_space, k8s_name) > ($2, $3)
		ORDER BY k8s_name_space, k8s_name
		LIMIT $1
	`
	sqlUpdate := `UPDATE package_revisions SET upstream_ref_name = $3 WHERE k8s_name_space = $1 AND k8s_name = $2`

	totalUpdated := 0
	lastNS, lastName := "", ""

	for {
		rows, err := GetDB().db.Query(ctx, sqlSelect, backfillBatchSize, lastNS, lastName)
		if err != nil {
			return fmt.Errorf("backfillUpstreamRefName: query failed after (%s, %s): %w", lastNS, lastName, err)
		}

		var updates []update
		rowsScanned := 0
		for rows.Next() {
			var ns, name, tasksJSON string
			if err := rows.Scan(&ns, &name, &tasksJSON); err != nil {
				rows.Close()
				return fmt.Errorf("backfillUpstreamRefName: scan failed: %w", err)
			}
			rowsScanned++
			lastNS, lastName = ns, name

			var tasks []porchapi.Task
			setValueFromJSON(tasksJSON, &tasks)
			upstreamName := extractUpstreamRefName(tasks)
			if upstreamName != "" {
				updates = append(updates, update{ns, name, upstreamName})
			}
		}
		rows.Close()

		if err := rows.Err(); err != nil {
			return fmt.Errorf("backfillUpstreamRefName: row iteration failed: %w", err)
		}

		if rowsScanned == 0 {
			break
		}

		// Update qualifying rows in a short-lived transaction.
		if len(updates) > 0 {
			tx, err := GetDB().db.BeginTx(ctx, nil)
			if err != nil {
				return fmt.Errorf("backfillUpstreamRefName: begin transaction failed: %w", err)
			}

			for _, u := range updates {
				if _, err := tx.ExecContext(ctx, sqlUpdate, u.ns, u.name, u.upstreamRefName); err != nil {
					tx.Rollback() //nolint:errcheck
					return fmt.Errorf("backfillUpstreamRefName: update failed for %s/%s: %w", u.ns, u.name, err)
				}
			}

			if err := tx.Commit(); err != nil {
				return fmt.Errorf("backfillUpstreamRefName: commit failed: %w", err)
			}

			totalUpdated += len(updates)
			klog.V(3).Infof("backfillUpstreamRefName: committed batch of %d rows (total so far: %d)", len(updates), totalUpdated)
		}

		if rowsScanned < backfillBatchSize {
			break
		}
	}

	if totalUpdated > 0 {
		klog.Infof("backfillUpstreamRefName: populated upstream_ref_name for %d package revisions", totalUpdated)
	}
	return nil
}

func lastPushedDbUpdatedAsNullTime(pr *dbPackageRevision) sql.NullTime {
	if pr.lastPushedDbUpdated == nil {
		return sql.NullTime{}
	}
	return sql.NullTime{Valid: true, Time: *pr.lastPushedDbUpdated}
}

// pkgRevSetLastPushedInDB records the pushed ext_pr_id and last_pushed_db_updated for a package
// revision without touching the `updated`/`updatedby` columns.
func pkgRevSetLastPushedInDB(ctx context.Context, prk key.PackageRevisionKey, extPRID kptfile.Locator, expectedUpdated time.Time) (bool, error) {
	_, span := tracer.Start(ctx, "dbpackagerevisionsql::pkgRevSetLastPushedInDB")
	defer span.End()

	// Guard against updates to published packages.
	sqlStatement := `
        UPDATE package_revisions SET ext_pr_id=$3, last_pushed_db_updated=$4
        WHERE k8s_name_space=$1 AND k8s_name=$2 AND updated=$4
          AND lifecycle NOT IN ('Published', 'DeletionProposed')
	`

	result, err := GetDB().db.Exec(ctx, sqlStatement, prk.K8SNS(), prk.K8SName(), valueAsJSON(extPRID), expectedUpdated)
	if err != nil {
		klog.Warningf("pkgRevSetLastPushedInDB: query failed for %+v: %q", prk, err)
		return false, err
	}

	rowsAffected, _ := result.RowsAffected()
	return rowsAffected == 1, nil
}
