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
	"errors"
	"fmt"
	"sort"
	"strings"

	kptfile "github.com/kptdev/kpt/api/kptfile/v1"
	"sigs.k8s.io/yaml"
)

// upstreamFields is decoded leniently, not with kpt's strict decoder: a Kptfile with an unknown
// field must still have its upstream indexed, or its upstream could be deleted.
type upstreamFields struct {
	Upstream *struct {
		Ref *struct {
			Name string `json:"name"`
		} `json:"ref"`
	} `json:"upstream"`
}

// Upstream is a PackageRevision that a package uses, as named by one of its Kptfiles.
type Upstream struct {
	// Name is the Kptfile's upstream.ref.name.
	Name string
	// Path is the Kptfile's directory, "" for the package's own Kptfile.
	Path string
}

// Result is what Scan found in a package's Kptfiles.
type Result struct {
	// Upstreams is ordered by path.
	Upstreams []Upstream
	// UnnamedUpstreams counts Kptfiles with an upstream but no upstream.ref.name (e.g. git-URL clones).
	UnnamedUpstreams int
}

// FromResources returns the upstream.ref.name of each Kptfile in a package. Invalid YAML is
// skipped and reported in the error, alongside the references that were found.
func FromResources(resources map[string]string) ([]Upstream, error) {
	result, err := Scan(resources)
	return result.Upstreams, err
}

// Scan is FromResources that also counts the Kptfiles whose upstream has no name.
func Scan(resources map[string]string) (Result, error) {
	var result Result
	var errs []error

	for resourceKey, content := range resources {
		dir, ok := kptfileDir(resourceKey)
		if !ok {
			continue
		}

		var kf upstreamFields
		if err := yaml.Unmarshal([]byte(content), &kf); err != nil {
			errs = append(errs, fmt.Errorf("decode %q: %w", resourceKey, err))
			continue
		}
		if kf.Upstream == nil {
			continue
		}
		if kf.Upstream.Ref == nil || kf.Upstream.Ref.Name == "" {
			result.UnnamedUpstreams++
			continue
		}
		result.Upstreams = append(result.Upstreams, Upstream{Name: kf.Upstream.Ref.Name, Path: dir})
	}

	sort.Slice(result.Upstreams, func(i, j int) bool { return result.Upstreams[i].Path < result.Upstreams[j].Path })
	return result, errors.Join(errs...)
}

// kptfileDir reports whether resourceKey is a Kptfile and, if so, the directory it is in.
func kptfileDir(resourceKey string) (string, bool) {
	if resourceKey == kptfile.KptFileName {
		return "", true
	}
	if dir, found := strings.CutSuffix(resourceKey, "/"+kptfile.KptFileName); found {
		return dir, true
	}
	return "", false
}
