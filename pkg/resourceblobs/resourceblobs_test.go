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

package resourceblobs

import (
	"bytes"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestSortedBlobs(t *testing.T) {
	blobs := map[string]string{}
	for _, v := range []string{"a", "b", "c", "d", "e"} {
		blobs[string(Hash(v))] = v
	}

	hashes, values := sortedBlobs(blobs)

	assert.Len(t, hashes, len(blobs))
	assert.True(t, sort.SliceIsSorted(hashes, func(i, j int) bool { return bytes.Compare(hashes[i], hashes[j]) < 0 }))
	for i, h := range hashes {
		assert.Equal(t, Hash(values[i]), h, "values line up with hashes")
	}

	emptyHashes, emptyValues := sortedBlobs(nil)
	assert.Empty(t, emptyHashes)
	assert.Empty(t, emptyValues)
}

func TestBlobChunks(t *testing.T) {
	big := strings.Repeat("x", insertMaxValueBytes/2+1)

	for name, tc := range map[string]struct {
		values []string
		want   [][2]int
	}{
		"empty":            {values: nil, want: nil},
		"one small":        {values: []string{"a"}, want: [][2]int{{0, 1}}},
		"all fit":          {values: []string{"a", "b", "c"}, want: [][2]int{{0, 3}}},
		"split by bytes":   {values: []string{big, big, "a"}, want: [][2]int{{0, 1}, {1, 3}}},
		"oversize alone":   {values: []string{"a", strings.Repeat("y", insertMaxValueBytes+1), "b"}, want: [][2]int{{0, 1}, {1, 2}, {2, 3}}},
		"oversize first":   {values: []string{strings.Repeat("y", insertMaxValueBytes+1), "b"}, want: [][2]int{{0, 1}, {1, 2}}},
		"split by rows":    {values: make([]string, InsertMaxRows+1), want: [][2]int{{0, InsertMaxRows}, {InsertMaxRows, InsertMaxRows + 1}}},
		"exactly one full": {values: make([]string, InsertMaxRows), want: [][2]int{{0, InsertMaxRows}}},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, blobChunks(tc.values))
		})
	}
}

func TestUpsertStatements(t *testing.T) {
	assert.Nil(t, UpsertStatements(nil, time.Minute))

	blobs := map[string]string{}
	for i := 0; i < InsertMaxRows+1; i++ {
		v := strings.Repeat("v", i)
		blobs[string(Hash(v))] = v
	}
	stmts := UpsertStatements(blobs, 30*time.Second)
	assert.Len(t, stmts, 2)

	var all [][]byte
	for _, s := range stmts {
		assert.Equal(t, upsertSQL, s.SQL)
		assert.Len(t, s.Args, 3)
		assert.Equal(t, 30.0, s.Args[2])
		all = append(all, s.Args[0].([][]byte)...)
	}
	assert.Len(t, all, len(blobs))
	assert.True(t, sort.SliceIsSorted(all, func(i, j int) bool { return bytes.Compare(all[i], all[j]) < 0 }),
		"blobs are in hash order across statements")
}

func TestTimingsFromEnv(t *testing.T) {
	defaults := DefaultTimings()

	for name, tc := range map[string]struct {
		vars map[string]string
		want Timings
	}{
		"unset uses defaults": {vars: nil, want: defaults},
		"empty uses defaults": {vars: map[string]string{envSweepInterval: "", envSweepGrace: ""}, want: defaults},
		"valid overrides": {
			vars: map[string]string{envSweepInterval: "5s", envSweepGrace: "20s"},
			want: Timings{Interval: 5 * time.Second, Grace: 20 * time.Second},
		},
		"malformed falls back per value": {
			vars: map[string]string{envSweepInterval: "soon", envSweepGrace: "20s"},
			want: Timings{Interval: defaultSweepInterval, Grace: 20 * time.Second},
		},
		"too small grace cannot weaken the safety margin": {
			vars: map[string]string{envSweepGrace: "1s"},
			want: defaults,
		},
		"too small interval falls back": {
			vars: map[string]string{envSweepInterval: "10ms"},
			want: defaults,
		},
	} {
		t.Run(name, func(t *testing.T) {
			// An empty value is treated as unset, and t.Setenv restores the original after the subtest.
			t.Setenv(envSweepInterval, "")
			t.Setenv(envSweepGrace, "")
			for k, v := range tc.vars {
				t.Setenv(k, v)
			}
			assert.Equal(t, tc.want, TimingsFromEnv())
		})
	}
}

func TestTouchAfterLeavesWritersHalfTheGrace(t *testing.T) {
	timings := Timings{Interval: time.Minute, Grace: 20 * time.Second}
	assert.Equal(t, 10*time.Second, timings.TouchAfter())
	assert.Less(t, timings.TouchAfter(), timings.Grace)
}

func TestWriteBoundStaysInsideTheSafeWindow(t *testing.T) {
	for _, grace := range []time.Duration{minSweepGrace, defaultSweepGrace} {
		timings := Timings{Interval: time.Minute, Grace: grace}
		assert.Less(t, timings.MaxWriteDuration(), timings.Grace-timings.TouchAfter(), "grace %v", grace)
	}
}

func TestPlanWrite(t *testing.T) {
	existing := map[string][]byte{
		"same.yaml":    Hash("same"),
		"changed.yaml": Hash("old"),
		"gone.yaml":    Hash("gone"),
	}
	desired := map[string]string{
		"same.yaml":    "same",
		"changed.yaml": "new",
		"added.yaml":   "shared",
		"copy.yaml":    "shared",
	}

	plan := PlanWrite(existing, desired)

	assert.ElementsMatch(t, []string{"changed.yaml", "added.yaml", "copy.yaml"}, plan.ChangedKeys)
	assert.Equal(t, []string{"gone.yaml"}, plan.RemovedKeys)
	for i, k := range plan.ChangedKeys {
		assert.Equal(t, Hash(desired[k]), plan.ChangedHashes[i], k)
	}
	// Two files with the same content need one blob; unchanged content needs none.
	assert.Equal(t, map[string]string{
		string(Hash("new")):    "new",
		string(Hash("shared")): "shared",
	}, plan.Blobs)
}

func TestPlanWriteNothingChanged(t *testing.T) {
	plan := PlanWrite(map[string][]byte{"a.yaml": Hash("a")}, map[string]string{"a.yaml": "a"})
	assert.Empty(t, plan.ChangedKeys)
	assert.Empty(t, plan.Blobs)
	assert.Empty(t, plan.RemovedKeys)
}

func TestSweepSQLChecksEveryReferrer(t *testing.T) {
	q := SweepSQL([]string{"resources", "package_revision_resources"})
	assert.Contains(t, q, "NOT EXISTS (SELECT 1 FROM resources r WHERE")
	assert.Contains(t, q, "NOT EXISTS (SELECT 1 FROM package_revision_resources r WHERE")
}
