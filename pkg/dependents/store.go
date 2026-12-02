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

// Package dependents is a rebuildable index of which PackageRevisions use which upstreams.
// Each row belongs to a source (API version); writers only touch their own source's rows.
package dependents

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"sort"
	"strings"
)

// Sources identify which API version's writer owns a row.
const (
	SourceV1Alpha1 = "v1alpha1"
)

// DBTX is satisfied by *sql.DB and *sql.Tx, so the index can join the content transaction.
type DBTX interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// Liveness maps a source to a SQL condition on alias d that holds while the row's dependent exists.
// Rows from sources without a rule always count (fail closed). Conditions must be code constants.
type Liveness map[string]string

// LegacyLiveness counts v1alpha1 rows only while the dependent is a non-main package revision.
func LegacyLiveness() Liveness {
	return Liveness{SourceV1Alpha1: `EXISTS (
		        SELECT 1 FROM package_revisions pr
		        WHERE pr.k8s_name_space=d.k8s_name_space AND pr.k8s_name=d.dependent AND pr.revision <> -1)`}
}

// sources returns the sources that have a rule, in a fixed order.
func (l Liveness) sources() []string {
	sources := make([]string, 0, len(l))
	for source := range l {
		sources = append(sources, source)
	}
	sort.Strings(sources)
	return sources
}

// filter returns the liveness condition and its arguments, numbering placeholders from $first.
func (l Liveness) filter(first int) (string, []any) {
	if len(l) == 0 {
		return "TRUE", nil
	}

	var args []any
	var placeholders, ruled []string
	for i, source := range l.sources() {
		placeholder := fmt.Sprintf("$%d", first+i)
		args = append(args, source)
		placeholders = append(placeholders, placeholder)
		ruled = append(ruled, fmt.Sprintf("(d.source = %s AND %s)", placeholder, l[source]))
	}
	return fmt.Sprintf("(d.source NOT IN (%s) OR %s)", strings.Join(placeholders, ", "), strings.Join(ruled, " OR ")), args
}

// Dependent is a PackageRevision that uses an upstream.
type Dependent struct {
	Name string
	// Path is where the upstream is cloned in the dependent, "" for the whole package.
	Path string
}

// dependentLockClass namespaces Lock's two-key advisory locks.
const dependentLockClass = 714_001

// Lock takes a transaction-scoped lock on one dependent's rows. Writers and rebuilds both take it,
// so a rebuild never overwrites rows with ones derived from older content. db must be a *sql.Tx.
func Lock(ctx context.Context, db DBTX, namespace, dependent string) error {
	if _, err := db.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1, hashtext($2))`,
		dependentLockClass, namespace+"/"+dependent); err != nil {
		return fmt.Errorf("lock dependents of %s/%s: %w", namespace, dependent, err)
	}
	return nil
}

// Replace sets one dependent's rows for source to upstreams, except the rows at the keep paths,
// which stay as they are. Callers keep the paths of unreadable Kptfiles, so a known edge is not lost.
func Replace(ctx context.Context, db DBTX, source, namespace, dependent string, upstreams []Upstream, keep []string) error {
	if _, err := db.ExecContext(ctx, `
		DELETE FROM package_dependents
		WHERE k8s_name_space=$1 AND dependent=$2 AND source=$3 AND NOT (path = ANY($4::text[]))`,
		namespace, dependent, source, nonNil(keep)); err != nil {
		return fmt.Errorf("delete dependents of %s/%s: %w", namespace, dependent, err)
	}
	if len(upstreams) == 0 {
		return nil
	}

	names := make([]string, len(upstreams))
	paths := make([]string, len(upstreams))
	for i, u := range upstreams {
		names[i] = u.Name
		paths[i] = u.Path
	}

	_, err := db.ExecContext(ctx, `
		INSERT INTO package_dependents (k8s_name_space, upstream_key, dependent, path, source)
		SELECT $1::text, t.u, $2::text, t.p, $3::text FROM UNNEST($4::text[], $5::text[]) AS t(u, p)
		ON CONFLICT DO NOTHING`,
		namespace, dependent, source, names, paths)
	if err != nil {
		return fmt.Errorf("insert dependents of %s/%s: %w", namespace, dependent, err)
	}
	return nil
}

// Delete removes every row of one dependent that belongs to source.
func Delete(ctx context.Context, db DBTX, source, namespace, dependent string) error {
	_, err := db.ExecContext(ctx,
		`DELETE FROM package_dependents WHERE k8s_name_space=$1 AND dependent=$2 AND source=$3`,
		namespace, dependent, source)
	if err != nil {
		return fmt.Errorf("delete dependents of %s/%s: %w", namespace, dependent, err)
	}
	return nil
}

// Find returns up to limit live dependents of the upstream, ordered by name. Each appears once,
// with its smallest path ("" for a whole-package dependent), so one cannot crowd out others.
func Find(ctx context.Context, db DBTX, live Liveness, namespace, upstream string, limit int) ([]Dependent, error) {
	if upstream == "" || limit <= 0 {
		return nil, nil
	}

	liveFilter, liveArgs := live.filter(4)
	rows, err := db.QueryContext(ctx, `
		SELECT d.dependent, min(d.path)
		FROM package_dependents d
		WHERE d.k8s_name_space=$1
		  AND d.upstream_key=$2
		  AND d.dependent <> $2
		  AND `+liveFilter+`
		GROUP BY d.dependent
		ORDER BY d.dependent
		LIMIT $3`,
		append([]any{namespace, upstream, limit}, liveArgs...)...)
	if err != nil {
		return nil, fmt.Errorf("find dependents of %s/%s: %w", namespace, upstream, err)
	}
	defer rows.Close()

	var found []Dependent
	for rows.Next() {
		var d Dependent
		if err := rows.Scan(&d.Name, &d.Path); err != nil {
			return nil, fmt.Errorf("scan dependents of %s/%s: %w", namespace, upstream, err)
		}
		found = append(found, d)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read dependents of %s/%s: %w", namespace, upstream, err)
	}
	return found, nil
}

// PruneOrphans removes rows whose liveness rule no longer holds and returns how many it removed.
func PruneOrphans(ctx context.Context, db DBTX, live Liveness) (int64, error) {
	var total int64
	for _, source := range live.sources() {
		res, err := db.ExecContext(ctx,
			`DELETE FROM package_dependents d WHERE d.source=$1 AND NOT (`+live[source]+`)`, source)
		if err != nil {
			return total, fmt.Errorf("prune orphaned %s dependents: %w", source, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return total, fmt.Errorf("count pruned %s dependents: %w", source, err)
		}
		total += n
	}
	return total, nil
}

// nonNil returns s, or an empty slice for nil, so it binds as an empty SQL array.
func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// Key identifies a dependent PackageRevision.
type Key struct {
	Namespace, Name string
}

// LockAll takes Lock for every key in one statement, in a fixed order, so batches cannot deadlock.
func LockAll(ctx context.Context, db DBTX, keys []Key) error {
	if len(keys) == 0 {
		return nil
	}
	ids := make([]string, len(keys))
	for i, k := range keys {
		ids[i] = k.Namespace + "/" + k.Name
	}
	sort.Strings(ids)
	if _, err := db.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1, hashtext(k)) FROM unnest($2::text[]) AS t(k)`,
		dependentLockClass, ids); err != nil {
		return fmt.Errorf("lock %d dependents: %w", len(keys), err)
	}
	return nil
}

// Rows returns the stored upstreams of each key for source, sorted.
func Rows(ctx context.Context, db DBTX, source string, keys []Key) (map[Key][]Upstream, error) {
	namespaces, names := splitKeys(keys)
	rows, err := db.QueryContext(ctx, `
		SELECT d.k8s_name_space, d.dependent, d.upstream_key, d.path
		FROM package_dependents d
		JOIN unnest($1::text[], $2::text[]) AS k(ns, name) ON d.k8s_name_space = k.ns AND d.dependent = k.name
		WHERE d.source = $3`, namespaces, names, source)
	if err != nil {
		return nil, fmt.Errorf("read rows of %d dependents: %w", len(keys), err)
	}
	defer rows.Close()

	stored := map[Key][]Upstream{}
	for rows.Next() {
		var k Key
		var u Upstream
		if err := rows.Scan(&k.Namespace, &k.Name, &u.Name, &u.Path); err != nil {
			return nil, fmt.Errorf("scan rows of %d dependents: %w", len(keys), err)
		}
		stored[k] = append(stored[k], u)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read rows of %d dependents: %w", len(keys), err)
	}
	for k := range stored {
		sortUpstreams(stored[k])
	}
	return stored, nil
}

// ReplaceAll sets the rows of every key in rows for source, in one delete and one insert.
func ReplaceAll(ctx context.Context, db DBTX, source string, rows map[Key][]Upstream) error {
	if len(rows) == 0 {
		return nil
	}
	keys := make([]Key, 0, len(rows))
	var insNS, insDeps, insUps, insPaths []string
	for k, ups := range rows {
		keys = append(keys, k)
		for _, u := range ups {
			insNS, insDeps, insUps, insPaths = append(insNS, k.Namespace), append(insDeps, k.Name), append(insUps, u.Name), append(insPaths, u.Path)
		}
	}
	namespaces, names := splitKeys(keys)
	if _, err := db.ExecContext(ctx, `
		DELETE FROM package_dependents d
		USING unnest($1::text[], $2::text[]) AS k(ns, name)
		WHERE d.k8s_name_space = k.ns AND d.dependent = k.name AND d.source = $3`,
		namespaces, names, source); err != nil {
		return fmt.Errorf("delete rows of %d dependents: %w", len(keys), err)
	}
	if len(insNS) == 0 {
		return nil
	}
	if _, err := db.ExecContext(ctx, `
		INSERT INTO package_dependents (k8s_name_space, upstream_key, dependent, path, source)
		SELECT t.ns, t.u, t.dep, t.p, $5::text FROM unnest($1::text[], $2::text[], $3::text[], $4::text[]) AS t(ns, dep, u, p)
		ON CONFLICT DO NOTHING`,
		insNS, insDeps, insUps, insPaths, source); err != nil {
		return fmt.Errorf("insert rows of %d dependents: %w", len(keys), err)
	}
	return nil
}

// Desired returns the rows a dependent should have: what Scan found, plus its stored rows at
// unreadable paths. Both inputs are sorted; so is the result.
func Desired(stored []Upstream, scanned Result) []Upstream {
	desired := slices.Clone(scanned.Upstreams)
	for _, u := range stored {
		if slices.Contains(scanned.Unreadable, u.Path) {
			desired = append(desired, u)
		}
	}
	sortUpstreams(desired)
	return desired
}

// sortUpstreams orders upstreams by path, then name.
func sortUpstreams(ups []Upstream) {
	sort.Slice(ups, func(i, j int) bool {
		if ups[i].Path != ups[j].Path {
			return ups[i].Path < ups[j].Path
		}
		return ups[i].Name < ups[j].Name
	})
}

func splitKeys(keys []Key) (namespaces, names []string) {
	namespaces, names = make([]string, len(keys)), make([]string, len(keys))
	for i, k := range keys {
		namespaces[i], names[i] = k.Namespace, k.Name
	}
	return namespaces, names
}
