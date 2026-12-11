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

package packagerevision

import (
	"context"
	"fmt"
	iofs "io/fs"
	"strings"

	"github.com/kptdev/kpt/api/runneroptions"
	"github.com/kptdev/kpt/pkg/fn"
	"github.com/kptdev/kpt/pkg/lib/kptops"
	"github.com/kptdev/porch/pkg/repository"
	"sigs.k8s.io/kustomize/kyaml/filesys"
)

// kptRenderer implements renderer using kpt's render library.
type kptRenderer struct {
	runtime       fn.FunctionRuntime
	runnerOptions runneroptions.RunnerOptions
}

// newKptRenderer creates a renderer backed by a kpt FunctionRuntime.
func newKptRenderer(runtime fn.FunctionRuntime, opts runneroptions.RunnerOptions) renderer {
	return &kptRenderer{runtime: runtime, runnerOptions: opts}
}

func (r *kptRenderer) Render(ctx context.Context, resources map[string]string) (*renderResult, error) {
	fs := filesys.MakeFsInMemory()
	pkgPath, err := repository.WriteResourcesToFS(fs, "", resources)
	if err != nil {
		return nil, fmt.Errorf("failed to write resources for render: %w", err)
	}

	if pkgPath == "" {
		return &renderResult{resources: resources}, nil
	}

	renderer := kptops.NewRenderer(r.runnerOptions)
	resultList, renderErr := renderer.Render(ctx, fs, fn.RenderOptions{
		PkgPath: pkgPath,
		Runtime: r.runtime,
	})

	// Read back from FS — honours save-on-render-failure on failure,
	// picks up rendered resources + kpt status conditions on success.
	fsResources, readErr := readResourcesFromFS(fs)
	if readErr != nil {
		return nil, fmt.Errorf("failed to read resources after render: %w", readErr)
	}

	return &renderResult{
		resources: fsResources,
		results:   resultList,
		err:       renderErr,
	}, nil
}

func readResourcesFromFS(fs filesys.FileSystem) (map[string]string, error) {
	contents := map[string]string{}
	if err := fs.Walk("/", func(p string, info iofs.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.Mode().IsRegular() {
			data, err := fs.ReadFile(p)
			if err != nil {
				return err
			}
			contents[strings.TrimPrefix(p, "/")] = string(data)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	return contents, nil
}
