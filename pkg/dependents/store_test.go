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

package dependents

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLivenessFilter(t *testing.T) {
	t.Run("no rules keeps every row", func(t *testing.T) {
		clause, args := Liveness(nil).filter(4)
		assert.Equal(t, "TRUE", clause)
		assert.Empty(t, args)
	})

	t.Run("one rule", func(t *testing.T) {
		clause, args := Liveness{"a": "COND_A"}.filter(4)
		assert.Equal(t, "(d.source NOT IN ($4) OR (d.source = $4 AND COND_A))", clause)
		assert.Equal(t, []any{"a"}, args)
	})

	t.Run("rules are ordered by source and numbered from the first placeholder", func(t *testing.T) {
		live := Liveness{"b": "COND_B", "a": "COND_A", "c": "COND_C"}
		for range 20 {
			clause, args := live.filter(7)
			assert.Equal(t,
				"(d.source NOT IN ($7, $8, $9) OR (d.source = $7 AND COND_A) OR (d.source = $8 AND COND_B) OR (d.source = $9 AND COND_C))",
				clause)
			assert.Equal(t, []any{"a", "b", "c"}, args)
		}
	})
}

func TestLegacyLivenessRulesOnlyV1Alpha1(t *testing.T) {
	assert.Equal(t, []string{SourceV1Alpha1}, LegacyLiveness().sources())
}

var errDB = errors.New("db failure")

// fakeDB fails Exec call number failExecAt (1-based; 0 never) and, if failQuery, every Query.
type fakeDB struct {
	failExecAt int
	failQuery  bool
	result     sql.Result
	execs      []string
}

func (f *fakeDB) ExecContext(_ context.Context, query string, _ ...any) (sql.Result, error) {
	f.execs = append(f.execs, query)
	if len(f.execs) == f.failExecAt {
		return nil, errDB
	}
	if f.result != nil {
		return f.result, nil
	}
	return driverResult(1), nil
}

func (f *fakeDB) QueryContext(context.Context, string, ...any) (*sql.Rows, error) {
	if f.failQuery {
		return nil, errDB
	}
	return nil, errors.New("fakeDB returns no rows")
}

type driverResult int64

func (r driverResult) LastInsertId() (int64, error) { return 0, nil }
func (r driverResult) RowsAffected() (int64, error) { return int64(r), nil }

type failingResult struct{}

func (failingResult) LastInsertId() (int64, error) { return 0, nil }
func (failingResult) RowsAffected() (int64, error) { return 0, errDB }

var oneUpstream = []Upstream{{Name: "up.pkg.v1", Path: "sub"}}

func TestReplace(t *testing.T) {
	t.Run("deletes then inserts", func(t *testing.T) {
		db := &fakeDB{}
		require.NoError(t, Replace(t.Context(), db, SourceV1Alpha1, "ns", "dep", oneUpstream, nil))
		require.Len(t, db.execs, 2)
		assert.Contains(t, db.execs[0], "DELETE FROM package_dependents")
		assert.Contains(t, db.execs[1], "INSERT INTO package_dependents")
	})

	t.Run("keep paths are excluded from the delete", func(t *testing.T) {
		db := &fakeDB{}
		require.NoError(t, Replace(t.Context(), db, SourceV1Alpha1, "ns", "dep", nil, []string{"bad"}))
		require.Len(t, db.execs, 1)
		assert.Contains(t, db.execs[0], "NOT (path = ANY(")
	})

	t.Run("no upstreams only deletes", func(t *testing.T) {
		db := &fakeDB{}
		require.NoError(t, Replace(t.Context(), db, SourceV1Alpha1, "ns", "dep", nil, nil))
		assert.Len(t, db.execs, 1)
	})

	t.Run("a failed delete stops before the insert", func(t *testing.T) {
		db := &fakeDB{failExecAt: 1}
		err := Replace(t.Context(), db, SourceV1Alpha1, "ns", "dep", oneUpstream, nil)
		require.ErrorIs(t, err, errDB)
		assert.ErrorContains(t, err, "delete dependents of ns/dep")
		assert.Len(t, db.execs, 1)
	})

	t.Run("a failed insert is reported", func(t *testing.T) {
		db := &fakeDB{failExecAt: 2}
		err := Replace(t.Context(), db, SourceV1Alpha1, "ns", "dep", oneUpstream, nil)
		require.ErrorIs(t, err, errDB)
		assert.ErrorContains(t, err, "insert dependents of ns/dep")
	})
}

func TestDeleteError(t *testing.T) {
	err := Delete(t.Context(), &fakeDB{failExecAt: 1}, SourceV1Alpha1, "ns", "dep")
	require.ErrorIs(t, err, errDB)
	assert.ErrorContains(t, err, "delete dependents of ns/dep")
}

func TestFind(t *testing.T) {
	t.Run("no upstream or no limit returns nothing without a query", func(t *testing.T) {
		db := &fakeDB{failQuery: true}
		for _, tc := range []struct {
			upstream string
			limit    int
		}{{"", 21}, {"up.pkg.v1", 0}, {"up.pkg.v1", -1}} {
			got, err := Find(t.Context(), db, LegacyLiveness(), "ns", tc.upstream, tc.limit)
			assert.NoError(t, err)
			assert.Nil(t, got)
		}
	})

	t.Run("a failed query is reported", func(t *testing.T) {
		_, err := Find(t.Context(), &fakeDB{failQuery: true}, LegacyLiveness(), "ns", "up.pkg.v1", 21)
		require.ErrorIs(t, err, errDB)
		assert.ErrorContains(t, err, "find dependents of ns/up.pkg.v1")
	})
}

func TestPruneOrphans(t *testing.T) {
	two := Liveness{"a": "TRUE", "b": "TRUE"}

	t.Run("no rules prunes nothing", func(t *testing.T) {
		db := &fakeDB{}
		n, err := PruneOrphans(t.Context(), db, nil)
		require.NoError(t, err)
		assert.Zero(t, n)
		assert.Empty(t, db.execs)
	})

	t.Run("one statement per source, counts summed", func(t *testing.T) {
		db := &fakeDB{result: driverResult(3)}
		n, err := PruneOrphans(t.Context(), db, two)
		require.NoError(t, err)
		assert.Equal(t, int64(6), n)
		assert.Len(t, db.execs, 2)
	})

	t.Run("a failed delete is reported with the rows removed so far", func(t *testing.T) {
		db := &fakeDB{failExecAt: 2, result: driverResult(3)}
		n, err := PruneOrphans(t.Context(), db, two)
		require.ErrorIs(t, err, errDB)
		assert.ErrorContains(t, err, "prune orphaned b dependents")
		assert.Equal(t, int64(3), n)
	})

	t.Run("a failed row count is reported", func(t *testing.T) {
		_, err := PruneOrphans(t.Context(), &fakeDB{result: failingResult{}}, two)
		require.ErrorIs(t, err, errDB)
		assert.ErrorContains(t, err, "count pruned a dependents")
	})
}

func TestLock(t *testing.T) {
	db := &fakeDB{}
	require.NoError(t, Lock(t.Context(), db, "ns", "dep"))
	require.Len(t, db.execs, 1)
	assert.Contains(t, db.execs[0], "pg_advisory_xact_lock")

	err := Lock(t.Context(), &fakeDB{failExecAt: 1}, "ns", "dep")
	require.ErrorIs(t, err, errDB)
	assert.ErrorContains(t, err, "lock dependents of ns/dep")
}

func TestNonNil(t *testing.T) {
	assert.Equal(t, []string{}, nonNil(nil))
	assert.Equal(t, []string{"a"}, nonNil([]string{"a"}))
}

func TestDesired(t *testing.T) {
	stored := []Upstream{{Name: "up.a", Path: "a"}, {Name: "up.bad", Path: "bad"}, {Name: "up.gone", Path: "gone"}}
	scanned := Result{Upstreams: []Upstream{{Name: "up.a2", Path: "a"}, {Name: "up.new", Path: "new"}}, Unreadable: []string{"bad"}}

	assert.Equal(t, []Upstream{{Name: "up.a2", Path: "a"}, {Name: "up.bad", Path: "bad"}, {Name: "up.new", Path: "new"}},
		Desired(stored, scanned), "scanned rows, plus stored rows at unreadable paths only")
	assert.Empty(t, Desired(nil, Result{}))
	assert.Equal(t, []Upstream{{Name: "up.bad", Path: "bad"}}, Desired(stored, Result{Unreadable: []string{"bad"}}))
}

func TestSortUpstreams(t *testing.T) {
	ups := []Upstream{{Name: "b", Path: "x"}, {Name: "a", Path: "x"}, {Name: "z", Path: ""}}
	sortUpstreams(ups)
	assert.Equal(t, []Upstream{{Name: "z", Path: ""}, {Name: "a", Path: "x"}, {Name: "b", Path: "x"}}, ups)
}

func TestLockAll(t *testing.T) {
	db := &fakeDB{}
	require.NoError(t, LockAll(t.Context(), db, nil))
	assert.Empty(t, db.execs, "no keys, no statement")

	require.NoError(t, LockAll(t.Context(), db, []Key{{"ns", "b"}, {"ns", "a"}}))
	require.Len(t, db.execs, 1, "one statement for the batch")
	assert.Contains(t, db.execs[0], "pg_advisory_xact_lock")

	err := LockAll(t.Context(), &fakeDB{failExecAt: 1}, []Key{{"ns", "a"}})
	require.ErrorIs(t, err, errDB)
	assert.ErrorContains(t, err, "lock 1 dependents")
}

func TestReplaceAll(t *testing.T) {
	rows := map[Key][]Upstream{{"ns", "a"}: oneUpstream, {"ns", "b"}: nil}

	t.Run("nothing to write", func(t *testing.T) {
		db := &fakeDB{}
		require.NoError(t, ReplaceAll(t.Context(), db, SourceV1Alpha1, nil))
		assert.Empty(t, db.execs)
	})

	t.Run("one delete and one insert", func(t *testing.T) {
		db := &fakeDB{}
		require.NoError(t, ReplaceAll(t.Context(), db, SourceV1Alpha1, rows))
		require.Len(t, db.execs, 2)
		assert.Contains(t, db.execs[0], "DELETE FROM package_dependents")
		assert.Contains(t, db.execs[1], "INSERT INTO package_dependents")
	})

	t.Run("only removals skip the insert", func(t *testing.T) {
		db := &fakeDB{}
		require.NoError(t, ReplaceAll(t.Context(), db, SourceV1Alpha1, map[Key][]Upstream{{"ns", "b"}: nil}))
		assert.Len(t, db.execs, 1)
	})

	t.Run("a failed delete stops before the insert", func(t *testing.T) {
		db := &fakeDB{failExecAt: 1}
		err := ReplaceAll(t.Context(), db, SourceV1Alpha1, rows)
		require.ErrorIs(t, err, errDB)
		assert.ErrorContains(t, err, "delete rows of 2 dependents")
		assert.Len(t, db.execs, 1)
	})

	t.Run("a failed insert is reported", func(t *testing.T) {
		err := ReplaceAll(t.Context(), &fakeDB{failExecAt: 2}, SourceV1Alpha1, rows)
		require.ErrorIs(t, err, errDB)
		assert.ErrorContains(t, err, "insert rows of 2 dependents")
	})
}

func TestRowsQueryError(t *testing.T) {
	_, err := Rows(t.Context(), &fakeDB{failQuery: true}, SourceV1Alpha1, []Key{{"ns", "a"}})
	require.ErrorIs(t, err, errDB)
	assert.ErrorContains(t, err, "read rows of 1 dependents")
}
