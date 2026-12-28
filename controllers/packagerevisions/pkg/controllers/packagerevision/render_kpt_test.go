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
	"errors"
	"io"
	iofs "io/fs"
	"net"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	kptfilev1 "github.com/kptdev/kpt/api/kptfile/v1"
	"github.com/kptdev/kpt/api/runneroptions"
	"github.com/kptdev/kpt/pkg/fn"
	"github.com/kptdev/porch/controllers/functionconfigs"
	"github.com/kptdev/porch/pkg/engine"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"sigs.k8s.io/kustomize/kyaml/filesys"
)

// fakeFunctionRuntime hands every pipeline function the same runner, or fails to resolve it.
type fakeFunctionRuntime struct {
	runner fn.FunctionRunner
	err    error
}

func (f *fakeFunctionRuntime) GetRunner(_ context.Context, _ *kptfilev1.Function) (fn.FunctionRunner, error) {
	return f.runner, f.err
}

// fakeFunctionRunner stands in for a KRM function: it receives the ResourceList on r and
// writes the (possibly modified) ResourceList to w.
type fakeFunctionRunner func(r io.Reader, w io.Writer) error

func (f fakeFunctionRunner) Run(r io.Reader, w io.Writer) error { return f(r, w) }

// pipelinePackage returns a package whose Kptfile runs one mutator function.
func pipelinePackage() map[string]string {
	return map[string]string{
		"Kptfile": `apiVersion: kpt.dev/v1
kind: Kptfile
metadata:
  name: pkg
pipeline:
  mutators:
  - image: example.com/fn/set-name:v1
`,
		"cm.yaml": `apiVersion: v1
kind: ConfigMap
metadata:
  name: cm-original
`,
	}
}

func TestNewKptRenderer(t *testing.T) {
	runtime := &fakeFunctionRuntime{}
	opts := runneroptions.RunnerOptions{}
	opts.InitDefaults("")

	r := newKptRenderer(runtime, opts)

	kr, ok := r.(*kptRenderer)
	require.True(t, ok, "newKptRenderer must return a *kptRenderer")
	assert.Same(t, runtime, kr.runtime)
	assert.Equal(t, opts, kr.runnerOptions)
}

func TestKptRendererSuccess(t *testing.T) {
	r := &kptRenderer{}
	resources := map[string]string{
		"Kptfile": `apiVersion: kpt.dev/v1
kind: Kptfile
metadata:
  name: test-pkg
`,
		"cm.yaml": `apiVersion: v1
kind: ConfigMap
metadata:
  name: test
`,
	}

	result, err := r.Render(t.Context(), resources)
	assert.NoError(t, err)
	assert.NotNil(t, result)
	assert.NoError(t, result.err)
	assert.Contains(t, result.resources, "Kptfile")
	assert.Contains(t, result.resources, "cm.yaml")
}

func TestKptRendererNoKptfile(t *testing.T) {
	r := &kptRenderer{}
	resources := map[string]string{"cm.yaml": "apiVersion: v1\nkind: ConfigMap\n"}

	result, err := r.Render(t.Context(), resources)
	assert.NoError(t, err)
	assert.NotNil(t, result)
	assert.NoError(t, result.err)
	assert.Equal(t, resources, result.resources)
	assert.Nil(t, result.results)
}

// TestKptRendererWriteResourcesFails covers the infrastructure failure where the resources
// cannot be laid out on the filesystem: "." and "" are not valid file names.
func TestKptRendererWriteResourcesFails(t *testing.T) {
	for _, name := range []string{".", ""} {
		t.Run("file name "+strconv.Quote(name), func(t *testing.T) {
			r := &kptRenderer{}

			result, err := r.Render(t.Context(), map[string]string{name: "content"})

			assert.Nil(t, result)
			assert.ErrorContains(t, err, "failed to write resources for render")
		})
	}
}

func TestKptRendererPipelineSuccess(t *testing.T) {
	runner := fakeFunctionRunner(func(in io.Reader, out io.Writer) error {
		data, err := io.ReadAll(in)
		if err != nil {
			return err
		}
		_, err = io.WriteString(out, strings.ReplaceAll(string(data), "name: cm-original", "name: cm-rendered"))
		return err
	})
	opts := runneroptions.RunnerOptions{}
	opts.InitDefaults("")
	r := &kptRenderer{runtime: &fakeFunctionRuntime{runner: runner}, runnerOptions: opts}

	result, err := r.Render(t.Context(), pipelinePackage())

	require.NoError(t, err)
	require.NotNil(t, result)
	assert.NoError(t, result.err)
	assert.NotNil(t, result.results, "a pipeline ran, so per-function results are reported")
	assert.Contains(t, result.resources["cm.yaml"], "name: cm-rendered", "the mutator's output is read back")
	assert.NotContains(t, result.resources["cm.yaml"], "cm-original")
	assert.Contains(t, result.resources, "Kptfile")
}

// TestKptRendererPipelineFailure checks that a failing function is reported on the result,
// not as an infrastructure error, and that the package is still read back.
func TestKptRendererPipelineFailure(t *testing.T) {
	runtimes := map[string]*fakeFunctionRuntime{
		"function returns an error": {runner: fakeFunctionRunner(func(io.Reader, io.Writer) error {
			return errors.New("function exploded")
		})},
		"runtime cannot resolve the function": {err: errors.New("no such function")},
	}
	for name, runtime := range runtimes {
		t.Run(name, func(t *testing.T) {
			opts := runneroptions.RunnerOptions{}
			opts.InitDefaults("")
			r := &kptRenderer{runtime: runtime, runnerOptions: opts}

			result, err := r.Render(t.Context(), pipelinePackage())

			require.NoError(t, err, "a pipeline failure is not an infrastructure failure")
			require.NotNil(t, result)
			assert.Error(t, result.err)
			assert.Contains(t, result.resources, "Kptfile")
			assert.Contains(t, result.resources["cm.yaml"], "cm-original", "the unrendered package is read back")
		})
	}
}

// TestKptRendererUnreachableFunctionRunner checks that the gRPC code of a failed call to
// the function runner survives kpt's error wrapping; executeRender retries on it.
func TestKptRendererUnreachableFunctionRunner(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := listener.Addr().String()
	require.NoError(t, listener.Close())

	runtime, err := engine.NewMultiFunctionRuntime(t.Context(), engine.MultiFunctionRuntimeOptions{
		PodEvaluatorAddress: address,
		FunctionConfigStore: &functionconfigs.FunctionConfigStore{},
	})
	require.NoError(t, err)
	opts := runneroptions.RunnerOptions{}
	opts.InitDefaults("")

	result, err := newKptRenderer(runtime, opts).Render(t.Context(), pipelinePackage())

	require.NoError(t, err)
	assert.Equal(t, codes.Unavailable, status.Code(result.err), "got: %v", result.err)
}

func TestReadResourcesFromFS(t *testing.T) {
	tests := map[string]struct {
		files map[string]string
		dirs  []string
		want  map[string]string
	}{
		"empty filesystem": {
			want: map[string]string{},
		},
		"top-level files drop the leading slash": {
			files: map[string]string{"/Kptfile": "kf", "/cm.yaml": "cm"},
			want:  map[string]string{"Kptfile": "kf", "cm.yaml": "cm"},
		},
		"nested files keep their relative path": {
			files: map[string]string{"/Kptfile": "kf", "/sub/dir/res.yaml": "res"},
			want:  map[string]string{"Kptfile": "kf", "sub/dir/res.yaml": "res"},
		},
		"directories are not reported": {
			files: map[string]string{"/a.yaml": "a"},
			dirs:  []string{"/empty", "/other/nested"},
			want:  map[string]string{"a.yaml": "a"},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			fs := filesys.MakeFsInMemory()
			for _, d := range tc.dirs {
				require.NoError(t, fs.MkdirAll(d))
			}
			for p, content := range tc.files {
				require.NoError(t, fs.MkdirAll(p[:strings.LastIndex(p, "/")+1]))
				require.NoError(t, fs.WriteFile(p, []byte(content)))
			}

			got, err := readResourcesFromFS(fs)

			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

// strictModeFS wraps an in-memory filesystem so Walk behaves like a real disk filesystem:
// directories report os.ModeDir, and an error returned by the callback for a directory
// fails the walk, as it does with filepath.Walk.
//
// kyaml's in-memory filesystem reports mode 0777 for every node, so IsRegular() is true
// for directories, and it discards errors returned for directories. Without this wrapper
// a test cannot tell whether readResourcesFromFS skips directories itself.
type strictModeFS struct {
	filesys.FileSystem
}

type dirModeInfo struct{ iofs.FileInfo }

func (d dirModeInfo) Mode() iofs.FileMode { return iofs.ModeDir | 0o755 }

func (f strictModeFS) Walk(path string, walkFn filepath.WalkFunc) error {
	var firstErr error
	err := f.FileSystem.Walk(path, func(p string, info iofs.FileInfo, err error) error {
		if info != nil && info.IsDir() {
			info = dirModeInfo{info}
		}
		cbErr := walkFn(p, info, err)
		if cbErr != nil && cbErr != filepath.SkipDir && firstErr == nil {
			firstErr = cbErr
		}
		return cbErr
	})
	if firstErr != nil {
		return firstErr
	}
	return err
}

// TestReadResourcesFromFSSkipsDirectories pins the IsRegular guard: on a filesystem that
// reports directory modes and propagates their errors, directories must not be read.
func TestReadResourcesFromFSSkipsDirectories(t *testing.T) {
	base := filesys.MakeFsInMemory()
	require.NoError(t, base.MkdirAll("/sub/empty"))
	require.NoError(t, base.WriteFile("/Kptfile", []byte("kf")))
	require.NoError(t, base.WriteFile("/sub/res.yaml", []byte("res")))

	got, err := readResourcesFromFS(strictModeFS{FileSystem: base})

	require.NoError(t, err)
	assert.Equal(t, map[string]string{"Kptfile": "kf", "sub/res.yaml": "res"}, got)
}

// failingFS wraps a real filesystem and injects a failure into Walk or ReadFile.
type failingFS struct {
	filesys.FileSystem
	walkErr error
	readErr error
}

func (f failingFS) Walk(path string, walkFn filepath.WalkFunc) error {
	if f.walkErr != nil {
		return walkFn(path, nil, f.walkErr)
	}
	return f.FileSystem.Walk(path, walkFn)
}

func (f failingFS) ReadFile(path string) ([]byte, error) {
	if f.readErr != nil {
		return nil, f.readErr
	}
	return f.FileSystem.ReadFile(path)
}

func TestReadResourcesFromFSErrors(t *testing.T) {
	base := filesys.MakeFsInMemory()
	require.NoError(t, base.WriteFile("/a.yaml", []byte("a")))

	tests := map[string]struct {
		fs      failingFS
		wantErr string
	}{
		"walk reports an error": {fs: failingFS{FileSystem: base, walkErr: errors.New("walk failed")}, wantErr: "walk failed"},
		"reading a file fails":  {fs: failingFS{FileSystem: base, readErr: errors.New("read failed")}, wantErr: "read failed"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := readResourcesFromFS(tc.fs)

			assert.Nil(t, got)
			assert.ErrorContains(t, err, tc.wantErr)
		})
	}
}
