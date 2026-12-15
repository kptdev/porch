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
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func kptfileWithRef(name, upstreamName string) string {
	return fmt.Sprintf(`apiVersion: kpt.dev/v1
kind: Kptfile
metadata:
  name: %s
upstream:
  type: git
  git:
    repo: http://gitea/blueprints.git
    directory: basepkg
    ref: basepkg/v1
  ref:
    name: %s
`, name, upstreamName)
}

const kptfileWithoutUpstream = "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: local\n"

const kptfileGitOnly = `apiVersion: kpt.dev/v1
kind: Kptfile
metadata:
  name: gitonly
upstream:
  type: git
  git:
    repo: http://gitea/blueprints.git
    directory: basepkg
    ref: basepkg/v1
`

func TestScan(t *testing.T) {
	tests := map[string]struct {
		resources map[string]string
		want      []Upstream
	}{
		"no resources": {},
		"no Kptfile": {
			resources: map[string]string{"README.md": "mentions blueprints.basepkg.v1", "cm.yaml": "kind: ConfigMap"},
		},
		"Kptfile without upstream": {
			resources: map[string]string{"Kptfile": kptfileWithoutUpstream},
		},
		"whole-package clone": {
			resources: map[string]string{"Kptfile": kptfileWithRef("pkg", "blueprints.basepkg.v1")},
			want:      []Upstream{{Name: "blueprints.basepkg.v1", Path: ""}},
		},
		"subpackage": {
			resources: map[string]string{
				"Kptfile":         kptfileWithoutUpstream,
				"network/Kptfile": kptfileWithRef("network", "blueprints.network.v2"),
			},
			want: []Upstream{{Name: "blueprints.network.v2", Path: "network"}},
		},
		"nested subpackages and root, ordered by path": {
			resources: map[string]string{
				"deep/sub/Kptfile": kptfileWithRef("sub", "blueprints.sub.v1"),
				"Kptfile":          kptfileWithRef("root", "blueprints.root.v1"),
				"a/Kptfile":        kptfileWithRef("a", "blueprints.a.v1"),
			},
			want: []Upstream{
				{Name: "blueprints.root.v1", Path: ""},
				{Name: "blueprints.a.v1", Path: "a"},
				{Name: "blueprints.sub.v1", Path: "deep/sub"},
			},
		},
		"same upstream in two subpackages": {
			resources: map[string]string{
				"x/Kptfile": kptfileWithRef("x", "blueprints.shared.v1"),
				"y/Kptfile": kptfileWithRef("y", "blueprints.shared.v1"),
			},
			want: []Upstream{
				{Name: "blueprints.shared.v1", Path: "x"},
				{Name: "blueprints.shared.v1", Path: "y"},
			},
		},
		"a mention outside upstream.ref.name does not count": {
			resources: map[string]string{
				"Kptfile": "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata:\n  name: p\ninfo:\n  description: based on blueprints.basepkg.v1\n",
			},
		},
		"files that only end in Kptfile are not Kptfiles": {
			resources: map[string]string{"NotAKptfile": kptfileWithRef("n", "blueprints.basepkg.v1")},
		},
		"unknown fields and another apiVersion do not hide the upstream": {
			resources: map[string]string{
				"a/Kptfile": "apiVersion: kpt.dev/v2\nkind: Kptfile\nmetadata:\n  name: a\nsomeNewField: {x: 1}\n" +
					"upstream:\n  type: git\n  extra: true\n  ref:\n    name: blueprints.a.v1\n    since: v9\n",
			},
			want: []Upstream{{Name: "blueprints.a.v1", Path: "a"}},
		},
		"flow style and quoted names": {
			resources: map[string]string{
				"a/Kptfile": "apiVersion: kpt.dev/v1\nkind: Kptfile\nmetadata: {name: a}\nupstream: {type: git, ref: {name: \"blueprints.a.v1\"}}\n",
			},
			want: []Upstream{{Name: "blueprints.a.v1", Path: "a"}},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := Scan(tt.resources)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got.Upstreams)
			assert.Empty(t, got.Unreadable)
		})
	}
}

func TestScanCountsUnnamedUpstreams(t *testing.T) {
	result, err := Scan(map[string]string{
		"Kptfile":     kptfileGitOnly,
		"a/Kptfile":   kptfileWithRef("a", "blueprints.a.v1"),
		"b/Kptfile":   kptfileGitOnly,
		"c/Kptfile":   kptfileWithoutUpstream,
		"README.md":   "text",
		"d/other.yml": kptfileGitOnly,
	})
	require.NoError(t, err)
	assert.Equal(t, []Upstream{{Name: "blueprints.a.v1", Path: "a"}}, result.Upstreams)
	assert.Equal(t, 2, result.UnnamedUpstreams, "Kptfiles with a git upstream but no ref.name")
}

func TestScanReportsUnreadableKptfilesAndKeepsTheRest(t *testing.T) {
	got, err := Scan(map[string]string{
		"bad/Kptfile":  "upstream:\n  ref:\n    name: blueprints.bad.v1\nkind: [unterminated\n",
		"good/Kptfile": kptfileWithRef("good", "blueprints.good.v1"),
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), `"bad/Kptfile"`)
	assert.Equal(t, []Upstream{{Name: "blueprints.good.v1", Path: "good"}}, got.Upstreams)
	assert.Equal(t, []string{"bad"}, got.Unreadable)
}
