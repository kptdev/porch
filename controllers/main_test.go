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

package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	configapi "github.com/kptdev/porch/api/porchconfig/v1alpha1"
	configtypes "github.com/kptdev/porch/config/types"
	"github.com/kptdev/porch/controllers/functionconfigs"
	mockclient "github.com/kptdev/porch/test/mockery/mocks/external/sigs.k8s.io/controller-runtime/pkg/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// --- reconcilerIsEnabled ---

func TestReconcilerIsEnabled_Wildcard(t *testing.T) {
	assert.True(t, reconcilerIsEnabled([]string{"*"}, "anything"))
}

func TestReconcilerIsEnabled_ExactMatch(t *testing.T) {
	assert.True(t, reconcilerIsEnabled([]string{"repositories", "packagerevisions"}, "repositories"))
	assert.False(t, reconcilerIsEnabled([]string{"repositories"}, "packagerevisions"))
}

func TestReconcilerIsEnabled_Empty(t *testing.T) {
	assert.False(t, reconcilerIsEnabled([]string{""}, "repositories"))
	assert.False(t, reconcilerIsEnabled([]string{}, "repositories"))
}

func TestReconcilerIsEnabled_EnvVar(t *testing.T) {
	tests := []struct {
		name       string
		envVal     string
		reconciler string
		want       bool
	}{
		{"true", "true", "repositories", true},
		{"TRUE", "TRUE", "repositories", true},
		{"1", "1", "repositories", true},
		{"yes", "yes", "repositories", true},
		{"YES", "YES", "repositories", true},
		{"false", "false", "repositories", false},
		{"0", "0", "repositories", false},
		{"no", "no", "repositories", false},
		{"empty", "", "repositories", false},
		{"random", "random", "repositories", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			envKey := "ENABLE_REPOSITORIES"
			t.Setenv(envKey, tt.envVal)
			got := reconcilerIsEnabled([]string{}, tt.reconciler)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestReconcilerIsEnabled_FlagTakesPrecedenceOverEnv(t *testing.T) {
	t.Setenv("ENABLE_REPOSITORIES", "false")
	assert.True(t, reconcilerIsEnabled([]string{"repositories"}, "repositories"))
}

// --- buildReconcilerMap ---

type fakeReconciler struct {
	name string
}

func (f *fakeReconciler) Name() string { return f.name }
func (f *fakeReconciler) Reconcile(context.Context, reconcile.Request) (reconcile.Result, error) {
	return reconcile.Result{}, nil
}
func (f *fakeReconciler) SetupWithManager(ctrl.Manager) error { return nil }

func TestBuildReconcilerMap(t *testing.T) {
	a := &fakeReconciler{name: "alpha"}
	b := &fakeReconciler{name: "beta"}

	m := buildReconcilerMap(a, b)

	require.Len(t, m, 2)
	assert.Equal(t, a, m["alpha"])
	assert.Equal(t, b, m["beta"])
}

func TestBuildReconcilerMap_Empty(t *testing.T) {
	m := buildReconcilerMap()
	assert.Empty(t, m)
}

// --- initScheme ---

func TestInitScheme(t *testing.T) {
	scheme, err := initScheme()
	require.NoError(t, err)
	require.NotNil(t, scheme)

	expectedGVKs := []schema.GroupVersionKind{
		{Group: "porch.kpt.dev", Version: "v1alpha1", Kind: "PackageRevision"},
		{Group: "porch.kpt.dev", Version: "v1alpha2", Kind: "PackageRevision"},
		{Group: "config.porch.kpt.dev", Version: "v1alpha1", Kind: "Repository"},
	}
	for _, gvk := range expectedGVKs {
		assert.True(t, scheme.Recognizes(gvk), "scheme should recognize %s", gvk)
	}
}

// --- reconcilers map ---

func TestReconcilersMapContainsAllReconcilers(t *testing.T) {
	expected := []string{"repositories", "packagerevisions", "packagevariants", "packagevariantsets"}
	for _, name := range expected {
		_, ok := reconcilers[name]
		assert.True(t, ok, "reconcilers map should contain %q", name)
	}
	assert.Len(t, reconcilers, len(expected))
}

// --- certDir flag ---

func TestCertDir(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want string
	}{
		{"default", nil, "/etc/webhook/certs"},
		{"override", []string{"--cert-dir=/custom/certs"}, "/custom/certs"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			certDir = ""
			_, err := parseFlags(tt.args)
			require.NoError(t, err)
			assert.Equal(t, tt.want, certDir)
		})
	}
}

func TestCertDirFromConfigFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte("controllers:\n  certDir: /from/file\n"), 0o600))
	certDir = ""
	_, err := parseFlags([]string{"--config=" + path})
	require.NoError(t, err)
	assert.Equal(t, "/from/file", certDir)
}

// --- kubeconfig flag ---

func TestKubeconfigFlagAccepted(t *testing.T) {
	// --kubeconfig is registered by controller-runtime on flag.CommandLine.
	_, err := parseFlags([]string{"--kubeconfig=/tmp/kubeconfig"})
	require.NoError(t, err)
}

// --- log-verbosity flag ---

func parseLogVerbosity(t *testing.T, args []string) int {
	t.Helper()
	controllerCfg = configtypes.Controllers{}
	_, err := parseFlags(args)
	require.NoError(t, err)
	return controllerCfg.LogVerbosity
}

func TestLogVerbosity(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want int
	}{
		{"default keeps the previous verbosity", nil, 2},
		{"override", []string{"--log-verbosity=3"}, 3},
		{"zero", []string{"--log-verbosity=0"}, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, parseLogVerbosity(t, tt.args))
		})
	}
}

// --- prePopulateFunctionConfigStore ---

func TestPrePopulateFunctionConfigStore_Success(t *testing.T) {
	items := []configapi.FunctionConfig{
		{
			Spec: configapi.FunctionConfigSpec{
				GoExecutor: &configapi.GoExecutorConfig{
					Tags: []string{"v0.4.1"},
				},
			},
		},
		{
			Spec: configapi.FunctionConfigSpec{
				BinaryExecutor: &configapi.BinaryExecutorConfig{
					Tags: []string{"v1.0.0"},
					Path: "/usr/local/bin/starlark",
				},
			},
		},
		{
			Spec: configapi.FunctionConfigSpec{},
		},
	}
	items[0].Name = "set-namespace"
	items[1].Name = "starlark"
	items[2].Name = "no-executor"

	mockReader := mockclient.NewMockReader(t)
	mockReader.EXPECT().List(mock.Anything, mock.AnythingOfType("*v1alpha1.FunctionConfigList"), mock.Anything).
		Run(func(_ context.Context, list client.ObjectList, _ ...client.ListOption) {
			list.(*configapi.FunctionConfigList).Items = items
		}).Return(nil)

	store := functionconfigs.NewFunctionConfigStore("ghcr.io/kptdev")
	prePopulateFunctionConfigStore(mockReader, store)

	_, ok := store.GetFunctionConfig("set-namespace")
	assert.True(t, ok, "set-namespace should be in store")
	_, ok = store.GetFunctionConfig("starlark")
	assert.True(t, ok, "starlark should be in store")
	_, ok = store.GetFunctionConfig("no-executor")
	assert.True(t, ok, "no-executor should be in store")
}

func TestPrePopulateFunctionConfigStore_ListError(t *testing.T) {
	mockReader := mockclient.NewMockReader(t)
	mockReader.EXPECT().List(mock.Anything, mock.Anything, mock.Anything).Return(assert.AnError)

	store := functionconfigs.NewFunctionConfigStore("ghcr.io/kptdev")
	prePopulateFunctionConfigStore(mockReader, store)

	_, ok := store.GetFunctionConfig("anything")
	assert.False(t, ok, "store should be empty after list error")
}

func TestPrePopulateFunctionConfigStore_SkipsInvalidExecutorTags(t *testing.T) {
	items := []configapi.FunctionConfig{
		{
			Spec: configapi.FunctionConfigSpec{
				Image: "set-namespace",
				GoExecutor: &configapi.GoExecutorConfig{
					Tags: []string{"*"},
				},
			},
		},
		{
			Spec: configapi.FunctionConfigSpec{
				Image:    "apply-replacements",
				Prefixes: []string{""},
				GoExecutor: &configapi.GoExecutorConfig{
					Tags: []string{"v0.4.1"},
				},
			},
		},
		{
			Spec: configapi.FunctionConfigSpec{
				Image: "starlark",
				BinaryExecutor: &configapi.BinaryExecutorConfig{
					Tags: []string{"*"},
					Path: "starlark",
				},
			},
		},
		{
			Spec: configapi.FunctionConfigSpec{
				Image:    "apply-setters",
				Prefixes: []string{""},
				BinaryExecutor: &configapi.BinaryExecutorConfig{
					Tags: []string{"v1.0.0"},
					Path: "apply-setters",
				},
			},
		},
	}
	items[0].Name = "set-namespace"
	items[1].Name = "apply-replacements"
	items[2].Name = "starlark"
	items[3].Name = "apply-setters"

	mockReader := mockclient.NewMockReader(t)
	mockReader.EXPECT().List(mock.Anything, mock.AnythingOfType("*v1alpha1.FunctionConfigList"), mock.Anything).
		Run(func(_ context.Context, list client.ObjectList, _ ...client.ListOption) {
			list.(*configapi.FunctionConfigList).Items = items
		}).Return(nil)

	store := functionconfigs.NewFunctionConfigStore("ghcr.io/kptdev")
	prePopulateFunctionConfigStore(mockReader, store)

	_, ok := store.GetProcessorFromCache("ghcr.io/kptdev/set-namespace:v0.4.1")
	assert.False(t, ok, "wildcard goExecutor tags must not be cached")
	_, ok = store.GetProcessorFromCache("ghcr.io/kptdev/apply-replacements:v0.4.1")
	assert.True(t, ok, "valid goExecutor tags should still be cached")

	_, ok = store.GetBinaryFromCache("ghcr.io/kptdev/starlark:v1.0.0")
	assert.False(t, ok, "wildcard binaryExecutor tags must not be cached")
	path, ok := store.GetBinaryFromCache("ghcr.io/kptdev/apply-setters:v1.0.0")
	assert.True(t, ok, "valid binaryExecutor tags should still be cached")
	assert.NotEmpty(t, path)

	_, ok = store.GetFunctionConfig("set-namespace")
	assert.True(t, ok, "invalid executor tags should not drop the stored FunctionConfig")
}

func TestPrePopulateFunctionConfigStore_EmptyList(t *testing.T) {
	mockReader := mockclient.NewMockReader(t)
	mockReader.EXPECT().List(mock.Anything, mock.AnythingOfType("*v1alpha1.FunctionConfigList"), mock.Anything).
		Return(nil)

	store := functionconfigs.NewFunctionConfigStore("ghcr.io/kptdev")
	prePopulateFunctionConfigStore(mockReader, store)

	assert.Equal(t, 0, len(store.List()))
}

// --- controllerStatefulSetName ---

func TestControllerStatefulSetName_StatefulSet(t *testing.T) {
	t.Setenv("POD_NAME", "porch-controllers-0")
	name, err := controllerStatefulSetName()
	require.NoError(t, err)
	assert.Equal(t, "porch-controllers", name)
}

func TestControllerStatefulSetName_StatefulSetWithMultipleHyphens(t *testing.T) {
	t.Setenv("POD_NAME", "my-multi-part-pod-5")
	name, err := controllerStatefulSetName()
	require.NoError(t, err)
	assert.Equal(t, "my-multi-part-pod", name)
}

func TestControllerStatefulSetName_DeploymentPod(t *testing.T) {
	t.Setenv("POD_NAME", "porch-controllers-abc123")
	name, err := controllerStatefulSetName()
	require.NoError(t, err)
	// Non-numeric suffix; return the pod name as workload name
	assert.Equal(t, "porch-controllers-abc123", name)
}

func TestControllerStatefulSetName_PodNameNoDash(t *testing.T) {
	t.Setenv("POD_NAME", "porch")
	name, err := controllerStatefulSetName()
	require.NoError(t, err)
	// No dash; return pod name as-is
	assert.Equal(t, "porch", name)
}

func TestControllerStatefulSetName_PodNameEndsWithDash(t *testing.T) {
	t.Setenv("POD_NAME", "pod-")
	name, err := controllerStatefulSetName()
	require.NoError(t, err)
	// Dash at the end with no ordinal; return pod name as-is
	assert.Equal(t, "pod-", name)
}

// --- controllerNamespace ---

func TestControllerNamespace_Success(t *testing.T) {
	tmpDir := t.TempDir()
	nsFile := tmpDir + "/namespace"
	err := os.WriteFile(nsFile, []byte("porch-system"), 0644)
	require.NoError(t, err)

	original := readNamespaceFile
	defer func() { readNamespaceFile = original }()
	readNamespaceFile = func() (string, error) { return "porch-system", nil }

	ns, err := controllerNamespace()
	require.NoError(t, err)
	assert.Equal(t, "porch-system", ns)
}

func TestControllerNamespace_WithWhitespace(t *testing.T) {
	original := readNamespaceFile
	defer func() { readNamespaceFile = original }()
	readNamespaceFile = func() (string, error) { return "  porch-system  \n", nil }

	ns, err := controllerNamespace()
	require.NoError(t, err)
	assert.Equal(t, "porch-system", ns)
}

func TestControllerNamespace_FileEmpty(t *testing.T) {
	original := readNamespaceFile
	defer func() { readNamespaceFile = original }()
	readNamespaceFile = func() (string, error) { return "", nil }

	_, err := controllerNamespace()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "namespace file is empty")
}

func TestControllerNamespace_FileNotFound(t *testing.T) {
	original := readNamespaceFile
	defer func() { readNamespaceFile = original }()
	readNamespaceFile = func() (string, error) { return "", assert.AnError }

	_, err := controllerNamespace()
	require.Error(t, err)
}

// --- initializeSharding ---

func TestInitializeSharding_DeploymentPod(t *testing.T) {
	// Deployment pod (no numeric ordinal) — sharding disabled
	t.Setenv("POD_NAME", "porch-controllers-abc123")

	// For Deployment pods, initializeSharding exits early before using mgr
	shard, err := initializeSharding(nil)

	require.NoError(t, err)
	require.NotNil(t, shard)
	assert.True(t, shard.Disabled(), "Deployment pod should have sharding disabled")
	assert.Equal(t, 0, shard.ShardID)
	assert.Equal(t, 1, shard.NumShards())
}

func TestInitializeSharding_StatefulSetPodNamespaceDiscoveryFails(t *testing.T) {
	// StatefulSet pod but namespace discovery fails — early exit, no mgr used
	t.Setenv("POD_NAME", "porch-controllers-0")

	original := readNamespaceFile
	defer func() { readNamespaceFile = original }()
	readNamespaceFile = func() (string, error) { return "", assert.AnError }

	shard, err := initializeSharding(nil)

	require.NoError(t, err)
	require.NotNil(t, shard)
	assert.True(t, shard.Disabled(), "should be disabled when namespace discovery fails")
	assert.Equal(t, 0, shard.ShardID)
	assert.Equal(t, 1, shard.NumShards())
}
