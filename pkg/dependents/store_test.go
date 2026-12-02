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
		require.NoError(t, Replace(t.Context(), db, SourceV1Alpha1, "ns", "dep", oneUpstream))
		require.Len(t, db.execs, 2)
		assert.Contains(t, db.execs[0], "DELETE FROM package_dependents")
		assert.Contains(t, db.execs[1], "INSERT INTO package_dependents")
	})

	t.Run("no upstreams only deletes", func(t *testing.T) {
		db := &fakeDB{}
		require.NoError(t, Replace(t.Context(), db, SourceV1Alpha1, "ns", "dep", nil))
		assert.Len(t, db.execs, 1)
	})

	t.Run("a failed delete stops before the insert", func(t *testing.T) {
		db := &fakeDB{failExecAt: 1}
		err := Replace(t.Context(), db, SourceV1Alpha1, "ns", "dep", oneUpstream)
		require.ErrorIs(t, err, errDB)
		assert.ErrorContains(t, err, "delete dependents of ns/dep")
		assert.Len(t, db.execs, 1)
	})

	t.Run("a failed insert is reported", func(t *testing.T) {
		db := &fakeDB{failExecAt: 2}
		err := Replace(t.Context(), db, SourceV1Alpha1, "ns", "dep", oneUpstream)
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
