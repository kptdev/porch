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

package sharding

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDisabled(t *testing.T) {
	for _, n := range []int32{0, 1} {
		s := NewSharding(0, n)
		assert.True(t, s.Disabled(), "NumShards=%d", n)
		// When disabled, every repo is owned regardless of shard id.
		assert.True(t, s.Owns("any-ns", "any-repo"), "NumShards=%d: sharding disabled owns everything", n)
	}
	assert.False(t, NewSharding(0, 2).Disabled())
}

func TestOwns_Deterministic(t *testing.T) {
	s := NewSharding(0, 4)
	// Same input must always map to the same answer.
	first := s.Owns("ns", "repo-a")
	for i := 0; i < 100; i++ {
		require.Equal(t, first, s.Owns("ns", "repo-a"), "Owns() not deterministic for ns/repo-a")
	}
}

func TestOwns_PartitionIsComplete_AndDisjoint(t *testing.T) {
	// Every repo must be owned by exactly one shard across the full shard set.
	const numShards = 5
	shards := make([]*Sharding, numShards)
	for i := range shards {
		shards[i] = NewSharding(i, numShards)
	}

	for r := 0; r < 1000; r++ {
		repo := fmt.Sprintf("repo-%d", r)
		owners := 0
		for _, s := range shards {
			if s.Owns("default", repo) {
				owners++
			}
		}
		assert.Equal(t, 1, owners, "repo %q must be owned by exactly 1 shard", repo)
	}
}

func TestOwns_DistributionSkew(t *testing.T) {
	// With many repos the hash should spread them roughly evenly. We assert a
	// loose bound (no shard gets more than 2x the fair share) to catch a badly
	// broken hash without being flaky.
	const (
		numShards = 4
		numRepos  = 10000
	)
	counts := make([]int, numShards)
	shards := make([]*Sharding, numShards)
	for i := range shards {
		shards[i] = NewSharding(i, numShards)
	}
	for r := 0; r < numRepos; r++ {
		repo := fmt.Sprintf("ns-%d/repo-%d", r%7, r)
		for i := 0; i < numShards; i++ {
			if shards[i].Owns("", repo) {
				counts[i]++
				break
			}
		}
	}
	fair := numRepos / numShards
	for i, got := range counts {
		assert.NotZero(t, got, "shard %d got 0 repos; hash not distributing", i)
		assert.LessOrEqual(t, got, 2*fair, "shard %d got %d repos (>2x fair share %d); distribution too skewed", i, got, fair)
	}
	t.Logf("distribution across %d shards for %d repos: %v (fair=%d)", numShards, numRepos, counts, fair)
}

func TestShardIndex_InRangeAndDeterministic(t *testing.T) {
	for n := 1; n <= 8; n++ {
		for i := 0; i < 50; i++ {
			name := fmt.Sprintf("repo-%d", i)
			idx := ShardIndex("ns", name, n)
			assert.GreaterOrEqual(t, idx, 0)
			assert.Less(t, idx, n)
			assert.Equal(t, idx, ShardIndex("ns", name, n))
		}
	}
}

func TestSetNumShards_DynamicMembership(t *testing.T) {
	// Simulates the membership watcher updating the count at runtime: a sharding
	// that starts disabled (count 1) becomes a live shard once membership
	// observes replicas > 1.
	s := NewSharding(1, 1)
	require.True(t, s.Disabled(), "precondition: NewSharding(1,1) should be disabled")
	assert.True(t, s.Owns("ns", "repo-x"), "disabled sharding should own everything")

	s.SetNumShards(4)
	assert.Equal(t, 4, s.NumShards())
	assert.False(t, s.Disabled(), "count 4 should not be disabled")
}

func TestResolveShardID(t *testing.T) {
	tests := []struct {
		name    string
		podName string
		want    int
	}{
		{"derive from ordinal", "porch-controllers-2", 2},
		{"derive ordinal 0", "porch-controllers-0", 0},
		{"no ordinal (Deployment pod) returns 0", "porch-controllers-7x9k2", 0},
		{"non-numeric ordinal (Deployment pod) returns 0", "porch-controllers-x", 0},
		{"empty pod name returns 0", "", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ResolveShardID(tt.podName)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestOwnedAt_MatchesOwnsForTheCurrentCount(t *testing.T) {
	for shardID := 0; shardID < 3; shardID++ {
		s := NewSharding(shardID, 3)
		for i := 0; i < 50; i++ {
			name := fmt.Sprintf("repo-%d", i)
			require.Equal(t, s.Owns("ns", name), s.OwnedAt("ns", name, 3), "shard %d: OwnedAt and Owns disagree for %s", shardID, name)
			require.True(t, s.OwnedAt("ns", name, 1), "a single shard owns every repository")
		}
	}
}
