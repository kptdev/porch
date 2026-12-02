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
	"fmt"
	"time"

	"github.com/kptdev/porch/api/porch/key"
	porchapi "github.com/kptdev/porch/api/porch/v1alpha1"
	cachetypes "github.com/kptdev/porch/pkg/cache/types"
	"github.com/kptdev/porch/pkg/dependents"
	"github.com/kptdev/porch/pkg/util/selector"
	mockcachetypes "github.com/kptdev/porch/test/mockery/mocks/porch/pkg/cache/types"
	"github.com/stretchr/testify/mock"
)

const depsUpstream = "blueprints.basepkg.v1"

// dependentsFixture is a repository and a helper to store package revisions in it.
type dependentsFixture struct {
	t    *DbTestSuite
	ns   string
	repo *dbRepository
}

func (t *DbTestSuite) newDependentsFixture(ns, repoName string) *dependentsFixture {
	mockCache := mockcachetypes.NewMockCache(t.T())
	cachetypes.CacheInstance = mockCache
	mockCache.EXPECT().GetRepository(mock.Anything).Return(&dbRepository{}).Maybe()

	return &dependentsFixture{t: t, ns: ns, repo: t.createTestRepo(ns, repoName)}
}

func (f *dependentsFixture) cleanup() {
	f.t.NoError(repoDeleteFromDB(f.t.Context(), f.repo.Key()))
}

// store writes a package revision with the given resources and returns it.
func (f *dependentsFixture) store(pkg, workspace string, revision int, resources map[string]string) *dbPackageRevision {
	dbPkg := f.t.createTestPkg(f.repo.Key(), pkg)
	pr := &dbPackageRevision{
		pkgRevKey: key.PackageRevisionKey{PkgKey: dbPkg.Key(), WorkspaceName: workspace, Revision: revision},
		lifecycle: porchapi.PackageRevisionLifecyclePublished,
		resources: resources,
	}
	f.t.Require().NoError(pkgRevWriteToDB(f.t.Context(), pr))
	return pr
}

// dependentsOf returns what the guard lookup reports for the upstream, as name and subpackage.
func (f *dependentsFixture) dependentsOf(upstream string) map[string]string {
	refs, err := findUpstreamRefsFromDB(f.t.Context(), f.ns, upstream, 21)
	f.t.Require().NoError(err)
	got := map[string]string{}
	for _, ref := range refs {
		got[ref.Name] = ref.Subpackage
	}
	return got
}

// indexRows counts the rows in the index for the namespace.
func (f *dependentsFixture) indexRows() int {
	var n int
	f.t.Require().NoError(GetDB().db.QueryRow(f.t.Context(),
		`SELECT count(*) FROM package_dependents WHERE k8s_name_space=$1`, f.ns).Scan(&n))
	return n
}

// TestDependentsIndexFollowsPush checks a content push adds, moves and removes index rows.
func (t *DbTestSuite) TestDependentsIndexFollowsPush() {
	f := t.newDependentsFixture("dep-push-ns", "dep-push-repo")
	defer f.cleanup()

	pr := f.store("parent", "v1", 1, map[string]string{
		"Kptfile": "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: parent\n",
	})
	t.Empty(f.dependentsOf(depsUpstream), "no subpackage yet")

	// Push content that adds a subpackage cloned from the upstream.
	pr.resources = map[string]string{
		"Kptfile":         "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: parent\n",
		"network/Kptfile": kptfileWithUpstreamRef("network", depsUpstream),
	}
	t.Require().NoError(pkgRevUpdateDB(t.Context(), pr, true))
	t.Equal(map[string]string{pr.Key().K8SName(): "network"}, f.dependentsOf(depsUpstream))

	// Push content that moves the subpackage to another upstream.
	pr.resources = map[string]string{
		"Kptfile":         "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: parent\n",
		"network/Kptfile": kptfileWithUpstreamRef("network", "blueprints.basepkg.v2"),
	}
	t.Require().NoError(pkgRevUpdateDB(t.Context(), pr, true))
	t.Empty(f.dependentsOf(depsUpstream), "the old upstream is released")
	t.Equal(map[string]string{pr.Key().K8SName(): "network"}, f.dependentsOf("blueprints.basepkg.v2"))

	// Push content that removes the subpackage.
	pr.resources = map[string]string{"Kptfile": "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: parent\n"}
	t.Require().NoError(pkgRevUpdateDB(t.Context(), pr, true))
	t.Empty(f.dependentsOf("blueprints.basepkg.v2"), "removing the subpackage releases its upstream")
	t.Zero(f.indexRows())

	// Push empty content.
	pr.resources = nil
	t.Require().NoError(pkgRevUpdateDB(t.Context(), pr, true))
	t.Zero(f.indexRows())
}

// TestDependentsIndexNotTouchedByMetadataWrites checks metadata-only writes keep the index.
func (t *DbTestSuite) TestDependentsIndexNotTouchedByMetadataWrites() {
	f := t.newDependentsFixture("dep-meta-ns", "dep-meta-repo")
	defer f.cleanup()

	pr := f.store("cloned", "v1", 1, map[string]string{"Kptfile": kptfileWithUpstreamRef("cloned", depsUpstream)})
	t.Equal(map[string]string{pr.Key().K8SName(): ""}, f.dependentsOf(depsUpstream))

	t.Require().NoError(pkgRevUpdateDB(t.Context(), pr, false))
	t.Equal(map[string]string{pr.Key().K8SName(): ""}, f.dependentsOf(depsUpstream))
}

// TestDependentsIndexRemovedWithRevision checks that deleting a revision removes its rows.
func (t *DbTestSuite) TestDependentsIndexRemovedWithRevision() {
	f := t.newDependentsFixture("dep-del-ns", "dep-del-repo")
	defer f.cleanup()

	pr := f.store("cloned", "v1", 1, map[string]string{"Kptfile": kptfileWithUpstreamRef("cloned", depsUpstream)})
	t.Equal(1, f.indexRows())

	t.Require().NoError(pkgRevDeleteFromDB(t.Context(), pr.Key()))
	t.Zero(f.indexRows())
	t.Empty(f.dependentsOf(depsUpstream))
}

// TestDependentsIndexSkipsMain checks that the main placeholder is not indexed, so it never blocks.
func (t *DbTestSuite) TestDependentsIndexSkipsMain() {
	f := t.newDependentsFixture("dep-main-ns", "dep-main-repo")
	defer f.cleanup()

	f.store("mainonly", "main", -1, map[string]string{"Kptfile": kptfileWithUpstreamRef("mainonly", depsUpstream)})
	t.Zero(f.indexRows())
	t.Empty(f.dependentsOf(depsUpstream))
}

// TestDependentsIndexIsPerNamespace checks a dependent never blocks across namespaces.
func (t *DbTestSuite) TestDependentsIndexIsPerNamespace() {
	f := t.newDependentsFixture("dep-ns-a", "dep-ns-repo")
	defer f.cleanup()

	f.store("cloned", "v1", 1, map[string]string{"Kptfile": kptfileWithUpstreamRef("cloned", depsUpstream)})
	t.NotEmpty(f.dependentsOf(depsUpstream))

	refs, err := findUpstreamRefsFromDB(t.Context(), "dep-ns-b", depsUpstream, 21)
	t.Require().NoError(err)
	t.Empty(refs)
}

// TestDependentsIndexIgnoresRowsOfDeletedRepositories checks rows orphaned by a repository cascade do not block.
func (t *DbTestSuite) TestDependentsIndexIgnoresRowsOfDeletedRepositories() {
	f := t.newDependentsFixture("dep-orphan-ns", "dep-orphan-repo")

	f.store("cloned", "v1", 1, map[string]string{"Kptfile": kptfileWithUpstreamRef("cloned", depsUpstream)})
	t.Require().NotEmpty(f.dependentsOf(depsUpstream))
	t.Equal(1, f.indexRows())

	t.Require().NoError(repoDeleteFromDB(t.Context(), f.repo.Key()))

	t.Equal(1, f.indexRows(), "the cascade leaves the index row behind")
	t.Empty(f.dependentsOf(depsUpstream), "but it no longer blocks")

	pruned, err := dependents.PruneOrphans(t.Context(), dbtxAdapter{db: GetDB().db}, dependents.LegacyLiveness())
	t.Require().NoError(err)
	t.GreaterOrEqual(pruned, int64(1))
	t.Zero(f.indexRows())
}

// TestDependentsIndexKeepsOtherSourcesRows checks the v1alpha1 writer leaves other sources' rows alone.
func (t *DbTestSuite) TestDependentsIndexKeepsOtherSourcesRows() {
	f := t.newDependentsFixture("dep-src-ns", "dep-src-repo")
	defer f.cleanup()
	defer func() {
		_, err := GetDB().db.Exec(t.Context(), `DELETE FROM package_dependents WHERE k8s_name_space=$1`, f.ns)
		t.NoError(err)
	}()

	_, err := GetDB().db.Exec(t.Context(),
		`INSERT INTO package_dependents (k8s_name_space, upstream_key, dependent, path, source)
		 VALUES ($1, $2, 'other.dependent.v1', '', 'v1alpha2'), ($1, $2, 'cloned.v1', '', 'v1alpha2')`,
		f.ns, depsUpstream)
	t.Require().NoError(err)

	pr := f.store("cloned", "v1", 1, map[string]string{"Kptfile": kptfileWithUpstreamRef("cloned", depsUpstream)})
	// A v1alpha1 rewrite that drops the reference removes only the v1alpha1 row.
	pr.resources = map[string]string{"Kptfile": "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: cloned\n"}
	t.Require().NoError(pkgRevUpdateDB(t.Context(), pr, true))

	var v1alpha2Rows int
	t.Require().NoError(GetDB().db.QueryRow(t.Context(),
		`SELECT count(*) FROM package_dependents WHERE k8s_name_space=$1 AND source='v1alpha2'`, f.ns).Scan(&v1alpha2Rows))
	t.Equal(2, v1alpha2Rows)

	got := f.dependentsOf(depsUpstream)
	t.Contains(got, "other.dependent.v1", "rows of other sources block as well")
}

// TestBackfillDependents checks the index is built from stored content, once per version.
func (t *DbTestSuite) TestBackfillDependents() {
	f := t.newDependentsFixture("dep-backfill-ns", "dep-backfill-repo")
	defer f.cleanup()

	cloned := f.store("cloned", "v1", 1, map[string]string{"Kptfile": kptfileWithUpstreamRef("cloned", depsUpstream)})
	parent := f.store("parent", "v1", 1, map[string]string{
		"Kptfile":         "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: parent\n",
		"network/Kptfile": kptfileWithUpstreamRef("network", depsUpstream),
	})
	f.store("plain", "v1", 1, map[string]string{"Kptfile": "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: plain\n"})
	// An unreadable Kptfile is skipped without hiding the package's other Kptfiles.
	f.store("broken", "v1", 1, map[string]string{
		"bad/Kptfile":  "upstream:\n  ref:\n    name: " + depsUpstream + "\nkind: [unterminated\n",
		"good/Kptfile": kptfileWithUpstreamRef("good", "blueprints.other.v1"),
	})
	f.store("mainonly", "main", -1, map[string]string{"Kptfile": kptfileWithUpstreamRef("mainonly", depsUpstream)})

	wipe := func() {
		_, err := GetDB().db.Exec(t.Context(), `DELETE FROM package_dependents WHERE k8s_name_space=$1`, f.ns)
		t.Require().NoError(err)
	}
	setState := func(value string) {
		t.Require().NoError(writeDependentsState(t.Context(), value))
	}
	want := map[string]string{cloned.Key().K8SName(): "", parent.Key().K8SName(): "network"}

	// First start: no state row at all.
	wipe()
	_, err := GetDB().db.Exec(t.Context(), `DELETE FROM package_dependents_state WHERE key=$1`, dependentsStateKey)
	t.Require().NoError(err)
	state, err := readDependentsState(t.Context())
	t.Require().NoError(err)
	t.Empty(state, "a missing state row reads as never built")
	t.Require().NoError(backfillDependents(t.Context()))
	t.Equal(want, f.dependentsOf(depsUpstream))
	state, err = readDependentsState(t.Context())
	t.Require().NoError(err)
	t.Equal(dependentsExtractorVersion, state)

	// An empty recorded value is also rebuilt.
	wipe()
	setState("")
	t.Require().NoError(backfillDependents(t.Context()))
	t.Equal(want, f.dependentsOf(depsUpstream))

	// With the current version recorded, it starts the repair instead of rebuilding.
	wipe()
	saved := runDependentsRepair
	repairs := 0
	runDependentsRepair = func(context.Context) { repairs++ }
	t.Require().NoError(backfillDependents(t.Context()))
	runDependentsRepair = saved
	t.Equal(1, repairs)
	t.Empty(f.dependentsOf(depsUpstream), "no synchronous rebuild")

	// A different recorded version triggers a rebuild.
	setState("0")
	t.Require().NoError(backfillDependents(t.Context()))
	t.Equal(want, f.dependentsOf(depsUpstream))

	// A rebuild is idempotent.
	setState("0")
	t.Require().NoError(backfillDependents(t.Context()))
	t.Equal(want, f.dependentsOf(depsUpstream))
	t.Len(f.dependentsOf("blueprints.other.v1"), 1, "the readable Kptfile of a package with a broken one is indexed")
	t.Equal(3, f.indexRows())
}

// TestBackfillDependentsBatches checks batching, including an exact multiple of the batch size.
func (t *DbTestSuite) TestBackfillDependentsBatches() {
	saved := dependentsBackfillBatchSize
	dependentsBackfillBatchSize = 3
	defer func() { dependentsBackfillBatchSize = saved }()

	for _, count := range []int{6, 7} {
		t.Run(fmt.Sprintf("%d revisions", count), func() {
			f := t.newDependentsFixture(fmt.Sprintf("dep-batch-%d-ns", count), "dep-batch-repo")
			defer f.cleanup()

			for i := range count {
				f.store(batchPackageName(i), "v1", 1, map[string]string{"Kptfile": kptfileWithUpstreamRef("p", depsUpstream)})
			}
			_, err := GetDB().db.Exec(t.Context(), `DELETE FROM package_dependents WHERE k8s_name_space=$1`, f.ns)
			t.Require().NoError(err)
			t.Require().NoError(writeDependentsState(t.Context(), ""))

			t.Require().NoError(backfillDependents(t.Context()))
			t.Equal(count, f.indexRows())
		})
	}
}

func batchPackageName(i int) string {
	return "pkg-" + string(rune('a'+i/26/26%26)) + string(rune('a'+i/26%26)) + string(rune('a'+i%26))
}

// TestDependentsLivenessIsPerSource checks each source's liveness rule applies only to its rows.
func (t *DbTestSuite) TestDependentsLivenessIsPerSource() {
	const ns = "dep-live-ns"
	const other = "v1alpha2"
	db := dbtxAdapter{db: GetDB().db}

	_, err := GetDB().db.Exec(t.Context(),
		`INSERT INTO package_dependents (k8s_name_space, upstream_key, dependent, path, source)
		 VALUES ($1, $2, 'live.one', '', $3), ($1, $2, 'dead.one', '', $3)`,
		ns, depsUpstream, other)
	t.Require().NoError(err)
	defer func() {
		_, err := GetDB().db.Exec(t.Context(), `DELETE FROM package_dependents WHERE k8s_name_space=$1`, ns)
		t.NoError(err)
	}()

	names := func(live dependents.Liveness) []string {
		found, err := dependents.Find(t.Context(), db, live, ns, depsUpstream, 21)
		t.Require().NoError(err)
		var got []string
		for _, e := range found {
			got = append(got, e.Name)
		}
		return got
	}

	t.Equal([]string{"dead.one", "live.one"}, names(nil), "no rules: every row counts")
	t.Equal([]string{"dead.one", "live.one"}, names(dependents.LegacyLiveness()),
		"the v1alpha1 rule does not apply to another source's rows")

	otherRule := dependents.Liveness{other: "d.dependent LIKE 'live.%'"}
	t.Equal([]string{"live.one"}, names(otherRule), "the source's own rule decides")

	both := dependents.LegacyLiveness()
	both[other] = otherRule[other]
	t.Equal([]string{"live.one"}, names(both), "rules for several sources combine")

	// Pruning is table-wide, so only check this namespace.
	pruned, err := dependents.PruneOrphans(t.Context(), db, otherRule)
	t.Require().NoError(err)
	t.GreaterOrEqual(pruned, int64(1))
	t.Equal([]string{"live.one"}, names(nil), "only the row the source's rule rejects is pruned")
}

// renameTable hides a table so statements on it fail for real, and returns its restore. The
// table is also restored at test end, so a failed assertion cannot break later tests.
func (t *DbTestSuite) renameTable(from string) func() {
	to := from + "_hidden"
	_, err := GetDB().db.Exec(t.Context(), "ALTER TABLE "+from+" RENAME TO "+to)
	t.Require().NoError(err)

	restored := false
	restore := func() {
		if restored {
			return
		}
		restored = true
		_, err := GetDB().db.Exec(context.Background(), "ALTER TABLE "+to+" RENAME TO "+from)
		t.NoError(err)
	}
	t.T().Cleanup(restore)
	return restore
}

// resourcesOf reads the stored resources of a revision.
func (t *DbTestSuite) resourcesOf(prk key.PackageRevisionKey) map[string]string {
	pr, err := pkgRevReadFromDB(t.Context(), prk, true, selector.AllFiles)
	t.Require().NoError(err)
	return pr.resources
}

// TestDependentsIndexFailureRollsBackContent checks a failed index write rolls back the content.
func (t *DbTestSuite) TestDependentsIndexFailureRollsBackContent() {
	f := t.newDependentsFixture("dep-atomic-ns", "dep-atomic-repo")
	defer f.cleanup()

	before := map[string]string{"Kptfile": "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: parent\n"}
	pr := f.store("parent", "v1", 1, before)

	pr.resources = map[string]string{
		"Kptfile":         before["Kptfile"],
		"network/Kptfile": kptfileWithUpstreamRef("network", depsUpstream),
	}
	restore := t.renameTable("package_dependents")
	err := pkgRevUpdateDB(t.Context(), pr, true)
	restore()

	t.Require().Error(err)
	t.ErrorContains(err, "indexing dependents of")
	t.Equal(before, t.resourcesOf(pr.Key()), "the content write is rolled back")
	t.Empty(f.dependentsOf(depsUpstream))

	// With the index back, the same write succeeds and both land.
	t.Require().NoError(pkgRevUpdateDB(t.Context(), pr, true))
	t.Equal(pr.resources, t.resourcesOf(pr.Key()))
	t.Len(f.dependentsOf(depsUpstream), 1)
}

// TestRevisionDeleteFailureKeepsBlocking checks a revision that fails to delete still blocks.
func (t *DbTestSuite) TestRevisionDeleteFailureKeepsBlocking() {
	f := t.newDependentsFixture("dep-del-fail-ns", "dep-del-fail-repo")
	defer f.cleanup()

	pr := f.store("cloned", "v1", 1, map[string]string{"Kptfile": kptfileWithUpstreamRef("cloned", depsUpstream)})

	restore := t.renameTable("resources")
	err := pkgRevDeleteFromDB(t.Context(), pr.Key())
	restore()

	t.Require().Error(err)
	_, err = pkgRevReadFromDB(t.Context(), pr.Key(), false, selector.AllFiles)
	t.NoError(err, "the revision is still there")
	t.Len(f.dependentsOf(depsUpstream), 1, "and still blocks its upstream")
}

// TestIndexDeleteFailureAbortsRevisionDelete checks the revision and its rows are deleted together.
func (t *DbTestSuite) TestIndexDeleteFailureAbortsRevisionDelete() {
	f := t.newDependentsFixture("dep-idx-del-fail-ns", "dep-idx-del-fail-repo")
	defer f.cleanup()

	pr := f.store("cloned", "v1", 1, map[string]string{"Kptfile": kptfileWithUpstreamRef("cloned", depsUpstream)})

	restore := t.renameTable("package_dependents")
	err := pkgRevDeleteFromDB(t.Context(), pr.Key())
	restore()

	t.Require().Error(err)
	_, err = pkgRevReadFromDB(t.Context(), pr.Key(), true, selector.AllFiles)
	t.NoError(err, "the revision is still there")
	t.NotEmpty(t.resourcesOf(pr.Key()), "with its resources")
	t.Len(f.dependentsOf(depsUpstream), 1, "and still blocks its upstream")

	t.Require().NoError(pkgRevDeleteFromDB(t.Context(), pr.Key()))
	t.Zero(f.indexRows())
}

// TestRevisionDeleteWaitsForDependentLock checks a delete cannot interleave with a writer of the same name.
func (t *DbTestSuite) TestRevisionDeleteWaitsForDependentLock() {
	f := t.newDependentsFixture("dep-del-lock-ns", "dep-del-lock-repo")
	defer f.cleanup()

	pr := f.store("cloned", "v1", 1, map[string]string{"Kptfile": kptfileWithUpstreamRef("cloned", depsUpstream)})

	holder, err := GetDB().db.BeginTx(t.Context(), nil)
	t.Require().NoError(err)
	defer holder.Rollback() //nolint:errcheck
	t.Require().NoError(dependents.Lock(t.Context(), holder, pr.Key().K8SNS(), pr.Key().K8SName()))

	done := make(chan error, 1)
	go func() { done <- pkgRevDeleteFromDB(t.Context(), pr.Key()) }()

	select {
	case err := <-done:
		t.Failf("delete did not wait for the lock", "finished with %v", err)
		return
	case <-time.After(500 * time.Millisecond):
	}
	t.Len(f.dependentsOf(depsUpstream), 1, "nothing is deleted while the lock is held")

	t.Require().NoError(holder.Commit())
	select {
	case err := <-done:
		t.Require().NoError(err)
	case <-time.After(30 * time.Second):
		t.FailNow("delete did not finish after the lock was released")
	}
	t.Zero(f.indexRows())
}

// TestUnreadableKptfileKeepsItsRows checks a push that breaks a Kptfile keeps that path's rows.
func (t *DbTestSuite) TestUnreadableKptfileKeepsItsRows() {
	f := t.newDependentsFixture("dep-unreadable-ns", "dep-unreadable-repo")
	defer f.cleanup()

	root := "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: parent\n"
	pr := f.store("parent", "v1", 1, map[string]string{
		"Kptfile":         root,
		"network/Kptfile": kptfileWithUpstreamRef("network", depsUpstream),
		"other/Kptfile":   kptfileWithUpstreamRef("other", "blueprints.other.v1"),
	})
	want := map[string]string{pr.Key().K8SName(): "network"}

	// network becomes unreadable; other is removed.
	pr.resources = map[string]string{"Kptfile": root, "network/Kptfile": "kind: [unterminated\n"}
	t.Require().NoError(pkgRevUpdateDB(t.Context(), pr, true))
	t.Equal(want, f.dependentsOf(depsUpstream), "the unreadable Kptfile's edge is kept")
	t.Empty(f.dependentsOf("blueprints.other.v1"), "a removed Kptfile's edge is dropped")

	// The rebuild keeps it too.
	t.Require().NoError(writeDependentsState(t.Context(), "0"))
	t.Require().NoError(backfillDependents(t.Context()))
	t.Equal(want, f.dependentsOf(depsUpstream))

	// Fixing the Kptfile replaces the edge; removing it releases the upstream.
	pr.resources = map[string]string{"Kptfile": root, "network/Kptfile": kptfileWithUpstreamRef("network", "blueprints.basepkg.v2")}
	t.Require().NoError(pkgRevUpdateDB(t.Context(), pr, true))
	t.Empty(f.dependentsOf(depsUpstream))
	pr.resources = map[string]string{"Kptfile": root}
	t.Require().NoError(pkgRevUpdateDB(t.Context(), pr, true))
	t.Zero(f.indexRows())
}

// TestRepairIndexesRevisionsWrittenWithoutRows checks a start with a current index repairs rows an
// older replica did not write.
func (t *DbTestSuite) TestRepairIndexesRevisionsWrittenWithoutRows() {
	f := t.newDependentsFixture("dep-repair-ns", "dep-repair-repo")
	defer f.cleanup()

	pr := f.store("cloned", "v1", 1, map[string]string{"Kptfile": kptfileWithUpstreamRef("cloned", depsUpstream)})
	t.Require().NoError(writeDependentsState(t.Context(), dependentsExtractorVersion))

	// An old replica writes content without index rows.
	_, err := GetDB().db.Exec(t.Context(), `DELETE FROM package_dependents WHERE k8s_name_space=$1`, f.ns)
	t.Require().NoError(err)
	t.Empty(f.dependentsOf(depsUpstream))

	saved := runDependentsRepair
	defer func() { runDependentsRepair = saved }()
	started := false
	runDependentsRepair = func(ctx context.Context) {
		started = true
		repairDependents(ctx)
	}

	_, err = (&DBCacheFactory{}).NewCache(t.Context(), cachetypes.CacheOptions{}, nil)
	t.Require().NoError(err)
	t.True(started, "a start with a current index runs the repair")
	t.Equal(map[string]string{pr.Key().K8SName(): ""}, f.dependentsOf(depsUpstream))
}

// TestUpdateKptfileContentKeepsIndex checks the single-file Kptfile write keeps subpackage rows.
func (t *DbTestSuite) TestUpdateKptfileContentKeepsIndex() {
	f := t.newDependentsFixture("dep-kfwrite-ns", "dep-kfwrite-repo")
	defer f.cleanup()

	root := "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: parent\n"
	pr := f.store("parent", "v1", 1, map[string]string{
		"Kptfile":         root,
		"network/Kptfile": kptfileWithUpstreamRef("network", depsUpstream),
	})
	t.Len(f.dependentsOf(depsUpstream), 1)

	// As a render-status update does: only the root Kptfile in memory.
	pr.resources = nil
	t.Require().NoError(pr.UpdateKptfileContent(t.Context(), root+"info:\n  description: updated\n"))

	t.Equal(map[string]string{pr.Key().K8SName(): "network"}, f.dependentsOf(depsUpstream))
}

// TestContentWriteWaitsForDependentLock checks a content write waits for a backfill's lock.
func (t *DbTestSuite) TestContentWriteWaitsForDependentLock() {
	f := t.newDependentsFixture("dep-lock-ns", "dep-lock-repo")
	defer f.cleanup()

	pr := f.store("parent", "v1", 1, map[string]string{"Kptfile": kptfileWithUpstreamRef("parent", depsUpstream)})

	// Hold the lock, as a backfill batch does.
	holder, err := GetDB().db.BeginTx(t.Context(), nil)
	t.Require().NoError(err)
	defer holder.Rollback() //nolint:errcheck
	t.Require().NoError(dependents.Lock(t.Context(), holder, pr.Key().K8SNS(), pr.Key().K8SName()))

	done := make(chan error, 1)
	go func() {
		update := *pr
		update.resources = map[string]string{"Kptfile": kptfileWithUpstreamRef("parent", "blueprints.basepkg.v2")}
		done <- pkgRevUpdateDB(t.Context(), &update, true)
	}()

	select {
	case err := <-done:
		t.Failf("content write did not wait for the lock", "finished with %v", err)
		return
	case <-time.After(500 * time.Millisecond):
	}
	t.Len(f.dependentsOf(depsUpstream), 1, "nothing is written while the lock is held")

	t.Require().NoError(holder.Commit())
	select {
	case err := <-done:
		t.Require().NoError(err)
	case <-time.After(30 * time.Second):
		t.FailNow("content write did not finish after the lock was released")
	}
	t.Empty(f.dependentsOf(depsUpstream))
	t.Len(f.dependentsOf("blueprints.basepkg.v2"), 1)
}

// TestBackfillClearsRowsOfRevisionWithoutKptfile checks a rebuild clears rows of revisions without a Kptfile.
func (t *DbTestSuite) TestBackfillClearsRowsOfRevisionWithoutKptfile() {
	f := t.newDependentsFixture("dep-stale-ns", "dep-stale-repo")
	defer f.cleanup()

	pr := f.store("nokptfile", "v1", 1, map[string]string{"README.md": "no Kptfile here"})
	_, err := GetDB().db.Exec(t.Context(),
		`INSERT INTO package_dependents (k8s_name_space, upstream_key, dependent, path, source)
		 VALUES ($1, $2, $3, '', $4)`, f.ns, depsUpstream, pr.Key().K8SName(), dependents.SourceV1Alpha1)
	t.Require().NoError(err)
	t.Len(f.dependentsOf(depsUpstream), 1, "the stale row blocks before the rebuild")

	t.Require().NoError(writeDependentsState(t.Context(), "0"))
	t.Require().NoError(backfillDependents(t.Context()))
	t.Empty(f.dependentsOf(depsUpstream))
	t.Zero(f.indexRows())
}

// TestFindListsEachDependentOnce checks a dependent with many subpackages takes one slot of the limit.
func (t *DbTestSuite) TestFindListsEachDependentOnce() {
	f := t.newDependentsFixture("dep-once-ns", "dep-once-repo")
	defer f.cleanup()

	many := map[string]string{"Kptfile": "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: many\n"}
	for i := range 5 {
		many[fmt.Sprintf("sub%d/Kptfile", i)] = kptfileWithUpstreamRef("s", depsUpstream)
	}
	a := f.store("a-many", "v1", 1, many)
	b := f.store("b-other", "v1", 1, map[string]string{"Kptfile": kptfileWithUpstreamRef("b", depsUpstream)})

	refs, err := findUpstreamRefsFromDB(t.Context(), f.ns, depsUpstream, 2)
	t.Require().NoError(err)
	t.Equal([]cachetypes.DownstreamReference{
		{Name: a.Key().K8SName(), Subpackage: "sub0"},
		{Name: b.Key().K8SName()},
	}, refs)
}

// TestBackfillDependentsErrors checks backfill failures are reported and stop the cache starting.
func (t *DbTestSuite) TestBackfillDependentsErrors() {
	f := t.newDependentsFixture("dep-backfill-err-ns", "dep-backfill-err-repo")
	defer f.cleanup()
	f.store("cloned", "v1", 1, map[string]string{"Kptfile": kptfileWithUpstreamRef("cloned", depsUpstream)})

	saved := runDependentsRepair
	runDependentsRepair = func(context.Context) {}
	defer func() { runDependentsRepair = saved }()

	newCache := func() error {
		_, err := (&DBCacheFactory{}).NewCache(t.Context(), cachetypes.CacheOptions{}, nil)
		return err
	}

	t.Run("state cannot be read", func() {
		t.Require().NoError(writeDependentsState(t.Context(), "0"))
		restore := t.renameTable("package_dependents_state")
		err := backfillDependents(t.Context())
		cacheErr := newCache()
		restore()

		t.ErrorContains(err, "backfillDependents: reading state")
		t.ErrorContains(cacheErr, "dependents index backfill failed")
	})

	t.Run("index cannot be written", func() {
		t.Require().NoError(writeDependentsState(t.Context(), "0"))
		restore := t.renameTable("package_dependents")
		err := backfillDependents(t.Context())
		restore()

		t.ErrorContains(err, "backfillDependents: indexing a batch")
		state, stateErr := readDependentsState(t.Context())
		t.Require().NoError(stateErr)
		t.Equal("0", state, "a failed backfill does not record the version, so it runs again")
	})

	t.Run("listing fails", func() {
		t.Require().NoError(writeDependentsState(t.Context(), "0"))
		restore := t.renameTable("package_revisions")
		err := backfillDependents(t.Context())
		restore()

		t.ErrorContains(err, "backfillDependents: listing revisions")
	})

	t.Run("content cannot be read", func() {
		t.Require().NoError(writeDependentsState(t.Context(), "0"))
		restore := t.renameTable("resources")
		err := backfillDependents(t.Context())
		restore()

		t.ErrorContains(err, "backfillDependents: indexing a batch")
	})

	t.Run("the cache starts once the backfill succeeds", func() {
		t.Require().NoError(writeDependentsState(t.Context(), "0"))
		t.Require().NoError(newCache())
		state, err := readDependentsState(t.Context())
		t.Require().NoError(err)
		t.Equal(dependentsExtractorVersion, state)
		t.Len(f.dependentsOf(depsUpstream), 1)
	})
}

// TestRepairLeavesUnchangedRowsAlone checks a repair with nothing to fix rewrites no rows.
func (t *DbTestSuite) TestRepairLeavesUnchangedRowsAlone() {
	f := t.newDependentsFixture("dep-norewrite-ns", "dep-norewrite-repo")
	defer f.cleanup()

	f.store("cloned", "v1", 1, map[string]string{"Kptfile": kptfileWithUpstreamRef("cloned", depsUpstream)})
	stale := f.store("stale", "v1", 1, map[string]string{"Kptfile": kptfileWithUpstreamRef("stale", depsUpstream)})
	_, err := GetDB().db.Exec(t.Context(),
		`DELETE FROM package_dependents WHERE k8s_name_space=$1 AND dependent=$2`, f.ns, stale.Key().K8SName())
	t.Require().NoError(err)

	// xmin changes whenever a row is rewritten.
	xmins := func() map[string]string {
		rows, err := GetDB().db.Query(t.Context(),
			`SELECT dependent, xmin::text FROM package_dependents WHERE k8s_name_space=$1`, f.ns)
		t.Require().NoError(err)
		defer rows.Close()
		got := map[string]string{}
		for rows.Next() {
			var dep, xmin string
			t.Require().NoError(rows.Scan(&dep, &xmin))
			got[dep] = xmin
		}
		t.Require().NoError(rows.Err())
		return got
	}
	before := xmins()

	repairDependents(t.Context())

	after := xmins()
	t.Len(after, 2, "the missing row is repaired")
	for dep, xmin := range before {
		t.Equal(xmin, after[dep], "the unchanged row of %s is not rewritten", dep)
	}
}
